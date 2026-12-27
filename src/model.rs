//! Resolve and pin the configured destination for each request. All upstream
//! authorization and routing stays on the host, including the model ID.
mod wire;

use anyhow::{Result, ensure};
use futures::StreamExt;
use reqwest::{Client, Url};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::{
    net::{IpAddr, SocketAddr},
    time::Duration,
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::UnixStream,
    time::{Instant, timeout},
};

const MAX_BODY: usize = 8 * 1024 * 1024;
const MAX_OUTPUT: usize = 32 * 1024 * 1024;
const PER_MINUTE: usize = 60;

#[derive(Clone, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "camelCase")]
pub struct Config {
    #[serde(default = "default_agent")]
    pub agent: String,
    endpoint: String,
    pub model: String,
    api_key: String,
    allow_private: bool,
    pub model_ref: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Input {
    endpoint: String,
    model: String,
    api_key: Option<String>,
    #[serde(default)]
    allow_private: bool,
}

pub fn default_agent() -> String {
    "opencode".into()
}

pub fn supported(agent: &str) -> bool {
    matches!(agent, "opencode" | "claude" | "codex" | "agy")
}

fn endpoint(raw: &str, agent: &str) -> Result<Url> {
    let version = if agent == "agy" { "/v1beta" } else { "/v1" };
    let url = Url::parse(raw).map_err(|_| anyhow::anyhow!("URL gateway không hợp lệ"))?;
    ensure!(
        raw.len() <= 1024
            && url.scheme() == "https"
            && url.host_str().is_some()
            && url.username().is_empty()
            && url.password().is_none()
            && url.query().is_none()
            && url.fragment().is_none()
            && url.path().ends_with(version),
        "Dùng HTTPS kết thúc bằng {version}, không kèm tài khoản, query hoặc fragment"
    );
    Ok(url)
}

fn permitted(ip: IpAddr, private: bool) -> bool {
    match ip.to_canonical() {
        IpAddr::V4(ip) => {
            let [a, b, c, d] = ip.octets();
            if a == 0
                || a >= 224
                || ip.is_loopback()
                || ip.is_link_local()
                || (a == 100 && (64..=127).contains(&b))
                || (a == 198 && (18..=19).contains(&b))
                || (a == 192 && b == 0 && c == 0)
                || [a, b, c, d] == [168, 63, 129, 16]
                || ip.is_documentation()
            {
                return false;
            }
            private || !ip.is_private()
        }
        IpAddr::V6(ip) => {
            let [a, b, ..] = ip.segments();
            // Only global unicast or explicitly consented ULA. Exclude transition ranges.
            (a & 0xe000 == 0x2000 && a != 0x2002 && !(a == 0x2001 && (b == 0 || b == 0xdb8)))
                || (private && ip.is_unique_local() && ip.to_string() != "fd00:ec2::254")
        }
    }
}

impl Input {
    pub fn update(self, agent: &str, prev: Option<&Config>) -> Result<Config> {
        ensure!(supported(agent), "Agent không hợp lệ");
        let url = endpoint(self.endpoint.trim().trim_end_matches('/'), agent)?;
        if let Ok(ip) = url
            .host_str()
            .unwrap_or_default()
            .trim_matches(['[', ']'])
            .parse()
        {
            ensure!(permitted(ip, self.allow_private), "Địa chỉ gateway bị chặn");
        }
        let model = self.model.trim();
        ensure!(
            !model.is_empty()
                && model.len() <= 200
                && model
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b"-._/:@+".contains(&b)),
            "Tên model không hợp lệ"
        );
        ensure!(
            agent != "agy" || wire::gemini_name(model),
            "Tên model Gemini không hợp lệ"
        );
        let same = prev.filter(|p| {
            p.agent == agent && p.endpoint == url.as_str() && p.allow_private == self.allow_private
        });
        let key = self
            .api_key
            .or_else(|| same.map(|p| p.api_key.clone()))
            .unwrap_or_default();
        ensure!(
            !key.is_empty() && key.len() <= 4096 && key.bytes().all(|b| b.is_ascii_graphic()),
            "Nhập API key mới khi đổi gateway hoặc phạm vi mạng"
        );
        Ok(Config {
            agent: agent.to_owned(),
            model_ref: same.filter(|p| p.model == model).map_or_else(
                || format!("{:032x}", rand::random::<u128>()),
                |p| p.model_ref.clone(),
            ),
            endpoint: url.to_string(),
            api_key: key,
            model: model.into(),
            allow_private: self.allow_private,
        })
    }
}

pub fn view(config: Option<&Config>) -> Value {
    match config {
        None => json!({"endpoint":"","model":"","modelRef":"","hasKey":false,"allowPrivate":false}),
        Some(c) => {
            json!({"endpoint":c.endpoint,"model":c.model,"modelRef":c.model_ref,"hasKey":!c.api_key.is_empty(),"allowPrivate":c.allow_private})
        }
    }
}

/// Inject a synthetic upstream for offline CLI integration tests. Only the two
/// reserved mock.invalid endpoints ever reach this function.
#[cfg(feature = "test-support")]
pub type Responder = fn(&str, Value) -> reqwest::Response;
#[cfg(feature = "test-support")]
static MOCK: std::sync::OnceLock<Responder> = std::sync::OnceLock::new();

#[cfg(feature = "test-support")]
pub fn set_test_responder(responder: Responder) {
    let _ = MOCK.set(responder);
}

async fn send(c: &Config, request: wire::Request) -> Result<reqwest::Response> {
    #[cfg(feature = "test-support")]
    if c.endpoint == "https://mock.invalid/v1" || c.endpoint == "https://mock.invalid/v1beta" {
        let responder = MOCK
            .get()
            .ok_or_else(|| anyhow::anyhow!("missing test responder"))?;
        return Ok(responder(&c.agent, request.body));
    }
    let mut url = endpoint(&c.endpoint, &c.agent)?;
    url.set_path(&format!("{}/{}", url.path(), request.path));
    if request.sse {
        url.set_query(Some("alt=sse"));
    }
    let host = url
        .host_str()
        .ok_or_else(|| anyhow::anyhow!("host"))?
        .trim_matches(['[', ']']);
    let addrs: Vec<SocketAddr> = tokio::net::lookup_host((host, url.port().unwrap_or(443)))
        .await?
        .collect();
    ensure!(
        !addrs.is_empty() && addrs.iter().all(|a| permitted(a.ip(), c.allow_private)),
        "blocked"
    );
    let client = Client::builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .resolve_to_addrs(host, &addrs)
        .connect_timeout(Duration::from_secs(10))
        .timeout(Duration::from_secs(180))
        .build()?;
    let post = client.post(url);
    let post = match c.agent.as_str() {
        "claude" => post
            .header("x-api-key", &c.api_key)
            .header("anthropic-version", "2023-06-01"),
        "agy" => post.header("x-goog-api-key", &c.api_key),
        _ => post.bearer_auth(&c.api_key),
    };
    Ok(post.json(&request.body).send().await?)
}

async fn error(stream: &mut UnixStream, status: u16) -> Result<()> {
    let msg = br#"{"error":{"message":"Sandbox model request refused or unavailable"}}"#;
    stream.write_u16(status).await?;
    stream.write_u32(msg.len() as u32).await?;
    stream.write_all(msg).await?;
    stream.write_u32(0).await?;
    Ok(())
}

async fn cancel(stream: &mut UnixStream, first: u8) -> Result<()> {
    let mut rest = [0; 3];
    timeout(Duration::from_secs(2), stream.read_exact(&mut rest)).await??;
    ensure!(first == 0 && rest == [0; 3], "unexpected model frame");
    Ok(())
}

pub(super) async fn serve(config: Config, mut stream: UnixStream) -> Result<()> {
    let mut window = Instant::now();
    let mut count = 0;
    loop {
        let n = stream.read_u32().await? as usize;
        // A client can cancel just as the last response frame leaves the socket.
        if n == 0 {
            continue;
        }
        ensure!(n <= MAX_BODY, "model request too large");
        let mut buf = vec![0; n];
        timeout(Duration::from_secs(15), stream.read_exact(&mut buf)).await??;
        if window.elapsed() >= Duration::from_secs(60) {
            window = Instant::now();
            count = 0;
        }
        if count >= PER_MINUTE {
            error(&mut stream, 429).await?;
            continue;
        }
        count += 1;
        let Some(body) = serde_json::from_slice(&buf)
            .ok()
            .and_then(|b| wire::request(b, &config.agent, &config.model).ok())
        else {
            error(&mut stream, 400).await?;
            continue;
        };
        let result = tokio::select! {
            result=timeout(Duration::from_secs(45),send(&config,body))=>result,
            byte=stream.read_u8()=>{
                cancel(&mut stream,byte?).await?;
                error(&mut stream,499).await?;
                continue;
            }
        };
        let Ok(Ok(response)) = result else {
            error(&mut stream, 502).await?;
            continue;
        };
        if !response.status().is_success() {
            error(
                &mut stream,
                if response.status().is_client_error() {
                    response.status().as_u16()
                } else {
                    502
                },
            )
            .await?;
            continue;
        }
        stream.write_u16(response.status().as_u16()).await?;
        let mut chunks = response.bytes_stream();
        let mut size = 0;
        loop {
            let part = tokio::select! {
                result=chunks.next()=>match result{Some(part)=>part?,None=>break},
                byte=stream.read_u8()=>{
                    cancel(&mut stream,byte?).await?;
                    break;
                }
            };
            size += part.len();
            ensure!(size <= MAX_OUTPUT, "model output too large");
            for slice in part.chunks(65536) {
                stream.write_u32(slice.len() as u32).await?;
                timeout(Duration::from_secs(15), stream.write_all(slice)).await??;
            }
        }
        stream.write_u32(0).await?;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn legacy_gateway_still_belongs_to_opencode() {
        let config: Config = serde_json::from_value(json!({
            "endpoint":"https://example.org/v1", "model":"legacy", "modelRef":"known",
            "apiKey":"sentinel", "allowPrivate":false
        }))
        .unwrap();
        assert_eq!(config.agent, "opencode");
        assert_eq!(view(Some(&config))["modelRef"], "known");
        assert!(!view(Some(&config)).to_string().contains("sentinel"));
    }
    #[test]
    fn rejects_reserved_and_unapproved_addresses() {
        for addr in [
            "127.0.0.1",
            "::1",
            "::ffff:127.0.0.1",
            "fe80::1",
            "169.254.169.254",
            "fd00:ec2::254",
            "100.100.100.200",
            "0.0.0.0",
        ] {
            assert!(!permitted(addr.parse().unwrap(), true));
        }
        for addr in ["192.168.0.5", "10.0.0.1", "fd01::1"] {
            assert!(!permitted(addr.parse().unwrap(), false));
            assert!(permitted(addr.parse().unwrap(), true));
        }
        assert!(permitted("8.8.8.8".parse().unwrap(), false));
    }
    #[test]
    fn changing_destination_invalidates_credentials() {
        let input = |s: &str, k: Option<&str>| Input {
            endpoint: s.into(),
            model: "test".into(),
            api_key: k.map(str::to_owned),
            allow_private: false,
        };
        let c = input("https://one.test/v1", Some("sentinel"))
            .update("opencode", None)
            .unwrap();
        assert!(!view(Some(&c)).to_string().contains("sentinel"));
        assert!(
            input("https://two.test/v1", None)
                .update("opencode", Some(&c))
                .is_err()
        );
        assert!(
            input("https://bad@two.test/v1", Some("sentinel"))
                .update("opencode", None)
                .is_err()
        );
        assert!(
            input("https://one.test/v1", None)
                .update("claude", Some(&c))
                .is_err()
        );
    }
}
