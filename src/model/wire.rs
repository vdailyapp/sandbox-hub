//! Route selection is entirely host-side. Never accept a guest URL, arbitrary
//! API operations, provider-managed tools or additional authentication fields.
use anyhow::{Result, bail, ensure};
use serde_json::{Map, Value, json};

const MAX_TOKENS: u64 = 16384;
type Fields = Map<String, Value>;

pub(super) struct Request {
    pub path: String,
    pub body: Value,
    pub sse: bool,
}

pub(super) fn gemini_name(model: &str) -> bool {
    model
        .as_bytes()
        .first()
        .is_some_and(u8::is_ascii_alphanumeric)
        && model
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"-._".contains(&b))
}

fn keep(obj: &mut Fields, keys: &[&str]) {
    obj.retain(|k, _| keys.contains(&k.as_str()));
}

fn cap(obj: &mut Fields, key: &str) {
    let tokens = obj.get(key).and_then(Value::as_u64).unwrap_or(MAX_TOKENS);
    obj.insert(key.into(), json!(tokens.clamp(1, MAX_TOKENS)));
}

fn chat(o: &mut Fields) {
    keep(
        o,
        &[
            "model",
            "messages",
            "tools",
            "tool_choice",
            "temperature",
            "top_p",
            "frequency_penalty",
            "presence_penalty",
            "stop",
            "stream",
            "stream_options",
            "max_tokens",
            "max_completion_tokens",
            "response_format",
            "parallel_tool_calls",
            "reasoning_effort",
        ],
    );
    if o.contains_key("max_completion_tokens") {
        o.remove("max_tokens");
        cap(o, "max_completion_tokens");
    } else {
        cap(o, "max_tokens");
    }
}

fn local_tools(o: &mut Fields, agent: &str) -> Result<()> {
    if let Some(tools) = o.get_mut("tools") {
        let Some(list) = tools.as_array_mut() else {
            bail!("invalid tools")
        };
        list.retain(|t| match agent {
            "agy" => t
                .as_object()
                .is_some_and(|obj| obj.len() == 1 && obj.contains_key("functionDeclarations")),
            "claude" => {
                t.get("input_schema").is_some() && t.get("type").is_none_or(|kind| kind == "custom")
            }
            "codex" => {
                matches!(
                    t["type"].as_str(),
                    Some("function" | "custom" | "namespace" | "tool_search")
                ) && t.get("execution").is_none_or(|v| v == "client")
            }
            _ => t["type"] == "function",
        });
    }
    Ok(())
}

fn gemini(o: &mut Fields, model: &str, op: &str) -> Result<String> {
    ensure!(
        gemini_name(model) && o.get("contents").is_some_and(Value::is_array),
        "invalid Gemini request"
    );
    let method = match op {
        "stream" => "streamGenerateContent",
        "generate" => "generateContent",
        "count" => "countTokens",
        _ => bail!("invalid Gemini operation"),
    };
    if op == "count" {
        keep(o, &["contents"]);
    } else {
        keep(
            o,
            &[
                "contents",
                "systemInstruction",
                "tools",
                "toolConfig",
                "generationConfig",
            ],
        );
        let Some(generation) = o
            .entry("generationConfig")
            .or_insert_with(|| json!({}))
            .as_object_mut()
        else {
            bail!("invalid generationConfig")
        };
        keep(
            generation,
            &[
                "temperature",
                "topP",
                "topK",
                "maxOutputTokens",
                "stopSequences",
                "responseMimeType",
                "responseSchema",
                "thinkingConfig",
            ],
        );
        cap(generation, "maxOutputTokens");
    }
    Ok(format!("models/{model}:{method}"))
}

pub(super) fn request(mut body: Value, agent: &str, model: &str) -> Result<Request> {
    let Some(o) = body.as_object_mut() else {
        bail!("invalid body")
    };
    ensure!(
        o.get("model").and_then(Value::as_str) == Some(model),
        "invalid model"
    );
    let operation = o.remove("_hubOp").unwrap_or(json!("generate"));
    let Some(op) = operation.as_str() else {
        bail!("invalid operation")
    };
    local_tools(o, agent)?;
    let messages = o.get("messages").is_some_and(Value::is_array);
    let path = match (agent, op) {
        ("opencode", "generate") if messages => {
            chat(o);
            "chat/completions".into()
        }
        ("claude", "count") if messages => {
            keep(
                o,
                &[
                    "model",
                    "messages",
                    "system",
                    "tools",
                    "tool_choice",
                    "thinking",
                ],
            );
            "messages/count_tokens".into()
        }
        ("claude", "generate") if messages => {
            keep(
                o,
                &[
                    "model",
                    "messages",
                    "system",
                    "tools",
                    "tool_choice",
                    "thinking",
                    "output_config",
                    "temperature",
                    "max_tokens",
                    "stream",
                    "top_p",
                    "stop_sequences",
                ],
            );
            cap(o, "max_tokens");
            "messages".into()
        }
        ("codex", "generate") if o.get("input").is_some_and(Value::is_array) => {
            keep(
                o,
                &[
                    "model",
                    "input",
                    "instructions",
                    "tools",
                    "tool_choice",
                    "parallel_tool_calls",
                    "stream",
                    "reasoning",
                    "include",
                    "text",
                    "max_output_tokens",
                ],
            );
            cap(o, "max_output_tokens");
            o.insert("store".into(), json!(false));
            "responses".into()
        }
        ("agy", _) => gemini(o, model, op)?,
        _ => bail!("invalid model request"),
    };
    Ok(Request {
        path,
        body,
        sse: op == "stream",
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn model_and_route_are_pinned() {
        for agent in ["opencode", "codex", "claude", "agy"] {
            assert!(
                request(
                    json!({"model":"other","messages":[],"contents":[],"input":[]}),
                    agent,
                    "test"
                )
                .is_err()
            );
            assert!(request(json!({"model":"test","_hubOp":"upload","messages":[],"contents":[],"input":[]}),agent,"test").is_err());
        }
        let clean = request(
            json!({"model":"test","messages":[],"url":"secret","max_tokens":99999999,"n":99}),
            "opencode",
            "test",
        )
        .unwrap()
        .body;
        assert!(clean.get("url").is_none() && clean.get("n").is_none());
        assert_eq!(clean["max_tokens"], MAX_TOKENS);
        let req = request(
            json!({"model":"test","_hubOp":"count","messages":[],"stream":true}),
            "claude",
            "test",
        )
        .unwrap();
        assert_eq!(req.path, "messages/count_tokens");
        assert_eq!(req.body, json!({"model":"test","messages":[]}));
        let req=request(json!({"model":"test","input":[],"store":true,"tools":[{"type":"function"},{"type":"mcp"}],"previous_response_id":"foreign"}),"codex","test").unwrap();
        assert_eq!(req.path, "responses");
        assert_eq!(
            req.body,
            json!({"model":"test","input":[],"max_output_tokens":MAX_TOKENS,"store":false,"tools":[{"type":"function"}]})
        );
        assert!(!gemini_name("../bad"));
        let req=request(json!({"model":"test","_hubOp":"stream","contents":[],"generationConfig":{"candidateCount":5}}),"agy","test").unwrap();
        assert!(req.sse);
        assert_eq!(req.path, "models/test:streamGenerateContent");
        assert_eq!(
            req.body,
            json!({"contents":[],"generationConfig":{"maxOutputTokens":MAX_TOKENS}})
        );
    }
}
