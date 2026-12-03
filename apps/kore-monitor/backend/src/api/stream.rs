//! SSE live stream: `GET /api/v1/events`.
//!
//! Parity with the Node backend: `ready` on connect, keepalive every 15s,
//! credential revalidation every 15s (`unauthorized` + close when revoked),
//! 15-minute lifetime (clients reconnect), per-token and instance-wide
//! stream caps, and a slow client is closed rather than queued.

use std::collections::HashMap;
use std::convert::Infallible;
use std::sync::Arc;
use std::time::Duration;

use axum::Extension;
use axum::extract::{Query, State};
use axum::http::header;
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use serde_json::json;
use tokio::sync::broadcast;
use tokio::sync::broadcast::error::RecvError;

use crate::AppState;
use crate::api::ApiError;
use crate::auth;
use crate::events::LiveEvent;

const KEEPALIVE_SECS: u64 = 15;
const LIFETIME_SECS: u64 = 15 * 60;

/// The next metrics event, or never when this stream did not ask for
/// metrics. Keeping the branch pending (instead of polling an unwatched
/// channel) means a `metrics=0` stream never holds a metrics ring slot.
async fn recv_metrics(
    receiver: &mut Option<broadcast::Receiver<Arc<LiveEvent>>>,
) -> Result<Arc<LiveEvent>, RecvError> {
    match receiver {
        Some(receiver) => receiver.recv().await,
        None => std::future::pending().await,
    }
}

/// GET /api/v1/events
pub async fn events(
    State(state): State<AppState>,
    Extension(authed): Extension<auth::Authed>,
    Query(params): Query<HashMap<String, String>>,
) -> Result<Response, ApiError> {
    // The middleware verified the credential (bearer or session cookie) and
    // passed it on, for the stream key and periodic revalidation.

    let credential = authed.credential;
    let key = credential.stream_key();
    let guard = state
        .events
        .try_open(&key)
        .ok_or_else(ApiError::stream_limit)?;
    // `metrics=0` opts a stream out of the high-volume samples (the
    // dashboard's roster-only watchers do); the default keeps the Node
    // contract. Only an opted-in stream subscribes to the metrics ring.
    let metrics_enabled = params.get("metrics").map(String::as_str) != Some("0");

    let mut control = state.events.subscribe();
    let mut metrics = metrics_enabled.then(|| state.events.subscribe_metrics());
    let pool = state.pool.clone();
    let sso = state.sso.clone();
    // A5: streams end at once on shutdown instead of holding the graceful
    // drain open for their 15-minute lifetime.
    let shutting_down = state.engine.shutdown_token().wait();
    let stream = async_stream::stream! {
        // Hold the slot for the stream's lifetime.
        let _guard = guard;

        yield Ok::<Event, Infallible>(Event::default().data(json!({"type": "ready"}).to_string()));

        let mut keepalive = tokio::time::interval_at(
            tokio::time::Instant::now() + Duration::from_secs(KEEPALIVE_SECS),
            Duration::from_secs(KEEPALIVE_SECS),
        );
        let lifetime = tokio::time::sleep(Duration::from_secs(LIFETIME_SECS));
        tokio::pin!(lifetime);
        tokio::pin!(shutting_down);

        loop {
            tokio::select! {
                _ = &mut lifetime => break,
                _ = &mut shutting_down => break,
                _ = keepalive.tick() => {
                    // A store error skips this round; only a definite
                    // "invalid" signs the client out.
                    if auth::still_valid(&pool, sso.as_deref(), &credential).await == Ok(false) {
                        yield Ok(Event::default().data(json!({"type": "unauthorized"}).to_string()));
                        break;
                    }
                    yield Ok(Event::default().comment("keepalive"));
                }
                received = control.recv() => match received {
                    Ok(event) => {
                        // Pre-serialized at publish time: no per-stream JSON work.
                        yield Ok(Event::default().data(event.data()));
                    }
                    // A lagging receiver means a slow client: drop it rather
                    // than queue stale telemetry.
                    Err(RecvError::Lagged(_)) => break,
                    Err(RecvError::Closed) => break,
                },
                received = recv_metrics(&mut metrics) => match received {
                    Ok(event) => {
                        yield Ok(Event::default().data(event.data()));
                    }
                    // Same slow-client rule for the high-volume ring.
                    Err(RecvError::Lagged(_)) => break,
                    Err(RecvError::Closed) => break,
                },
            }
        }
    };

    let mut response = Sse::new(stream)
        .keep_alive(KeepAlive::default())
        .into_response();
    let response_headers = response.headers_mut();
    response_headers.insert(
        header::CACHE_CONTROL,
        "no-cache, no-transform".parse().unwrap(),
    );
    response_headers.insert("x-accel-buffering", "no".parse().unwrap());
    Ok(response)
}
