//! Run Linux microVMs with the Sandbox Hub platform helpers.
//!
//! Use a multi-thread Tokio runtime. Keep [Session::run] alive through shutdown,
//! call [Session::stop] to request termination, and retain the session until
//! the platform helper acknowledges cleanup. See the examples for a full client.
mod backend;
mod files;
pub mod model;
mod session;
mod terminal;

pub use backend::{Backend, Catalog, NAME};
pub use files::Project;
pub use session::{Events, Launch, Outcome, Session, Transport};
pub use terminal::Terminal;
