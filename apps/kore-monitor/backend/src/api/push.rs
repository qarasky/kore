//! The agent push endpoint: `/api/push/{pushToken}` (+ `?telemetry=1`).
//!
//! Exact contract the Go agent uses today: legacy GET/POST pushes always
//! create a heartbeat; telemetry POSTs on the 1Hz cadence take the fast
//! path (no heartbeat row) while the previous beat is UP and the heartbeat
//! spacing has not elapsed. Metrics ride along on both paths — and a
//! metrics problem answers 400 without ever pretending the host is dead:
//! the heartbeat is recorded first, only the metrics are dropped.
//!
//! Status codes are a contract with the agent, which quarantines a 400 as
//! permanent and retries everything else: 400 is reserved for payloads that
//! would fail identically on retry (invalid metrics, a non-empty body that
//! is not JSON). A storage failure is transient and answers 503 with a
//! jittered `Retry-After`, so the agent keeps the sample and the fleet does
//! not retry in lockstep against a database that is already struggling.

use std::collections::HashMap;
use std::io::Read;

use axum::Json;
use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, HeaderValue, Method, StatusCode, header};
use axum::response::{IntoResponse, Response};
use chrono::Utc;
use flate2::read::GzDecoder;
use serde_json::{Value, json};

use crate::AppState;
use crate::heartbeats::{self, DOWN, UP};
use crate::metrics::{self, StoreError};
use crate::monitors::Monitor;

/// Node's ping ceiling: 100 billion ms (~3.17 years).
const MAX_PING_MS: f64 = 100_000_000_000.0;
/// Transport cap for an agent push, matching the router's
/// `DefaultBodyLimit`. A gzip body is capped at the same size *after*
/// decompression, so a small compressed payload cannot expand without bound.
pub const MAX_BODY_BYTES: usize = 256 * 1024;
/// `Retry-After` range for storage failures, in seconds (jittered).
pub const RETRY_AFTER_SECS: std::ops::RangeInclusive<u64> = 5..=30;

/// GET/POST /api/push/{pushToken}
pub async fn push(
    State(state): State<AppState>,
    Path(push_token): Path<String>,
    Query(params): Query<HashMap<String, String>>,
    method: Method,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    // Explicit token-family errors: an operator or backup credential in the
    // push URL is a configuration mistake, not a deleted monitor. Say so
    // instead of answering the generic "not found or not active".
    match crate::auth::token_kind(&push_token) {
        crate::auth::TokenKind::Operator => {
            return crate::auth::operator_token_on_agent_api("/api/push/{pushToken}");
        }
        crate::auth::TokenKind::BackupAgent => {
            return crate::auth::backup_token_on_metric_agent_api("/api/push/{pushToken}");
        }
        crate::auth::TokenKind::Legacy => {
            match crate::auth::known_operator_token(&state.pool, &push_token).await {
                Ok(true) => {
                    return crate::auth::operator_token_on_agent_api("/api/push/{pushToken}");
                }
                Ok(false) => {}
                Err(error) => {
                    tracing::error!("push: token kind check: {error}");
                    return unavailable("Storage unavailable, retry later.");
                }
            }
        }
        crate::auth::TokenKind::PushAgent | crate::auth::TokenKind::Other => {}
    }

    let monitor = match sqlx::query_as::<_, Monitor>(
        "SELECT * FROM monitors WHERE push_token = ? AND active = 1",
    )
    .bind(&push_token)
    .fetch_optional(&state.pool)
    .await
    {
        Ok(Some(monitor)) => monitor,
        Ok(None) => return not_found("Monitor not found or not active."),
        Err(error) => {
            // Not a 404: the agent would treat a database hiccup as a bad
            // token. The token was simply not checked.
            tracing::error!("push: token lookup: {error}");
            return unavailable("Storage unavailable, retry later.");
        }
    };

    let body = match decoded_body(&headers, body) {
        Ok(body) => body,
        Err(response) => return response,
    };
    // The decompressed length, not the compressed one: a within-cap body
    // proves the `metrics` subtree is within `METRICS_MAX_BYTES` without
    // re-serializing it on the 1 Hz path.
    let body_len = body.len();

    let msg = params
        .get("msg")
        .filter(|msg| !msg.is_empty())
        .cloned()
        .unwrap_or_else(|| "OK".to_string());

    // Node: `parseFloat(ping) || null` — a non-numeric ping is no ping;
    // only an out-of-range value is an error.
    let ping = params
        .get("ping")
        .and_then(|raw| raw.parse::<f64>().ok())
        .filter(|value| value.is_finite());
    if let Some(value) = ping
        && (value < 0.0 || value > MAX_PING_MS)
    {
        return not_found(&format!(
            "Invalid ping value. Must be between 0 and {MAX_PING_MS} ms."
        ));
    }

    let status_param = params.get("status").map(String::as_str).unwrap_or("up");
    let requested = if status_param == "up" { UP } else { DOWN };
    let explicit_down = status_param == "down";

    // A body that is present but not JSON used to be accepted with
    // `{"ok":true}` and its metrics silently lost. It still counts as a
    // heartbeat (the host is alive), but the answer is 400 so the sender
    // learns its payload is broken.
    let (mut payload, body_error): (Option<Value>, Option<String>) =
        if body.iter().all(u8::is_ascii_whitespace) {
            (None, None)
        } else {
            match serde_json::from_slice(&body) {
                Ok(value) => (Some(value), None),
                Err(error) => (None, Some(format!("body is not valid JSON: {error}"))),
            }
        };
    // `metrics` may be any non-null JSON value; validation owns the shape
    // error so a broken payload answers 400 with the Node message. Moving it
    // out of the body (`take`) replaces a deep clone of the 15-64 KB subtree
    // with a pointer swap on the hottest path.
    let metrics_value = payload
        .as_mut()
        .and_then(|value| value.get_mut("metrics"))
        .filter(|metrics| !metrics.is_null())
        .map(Value::take);
    let telemetry = method == Method::POST
        && params.get("telemetry").map(String::as_str) == Some("1")
        && metrics_value.is_some();
    let now_ms = Utc::now().timestamp_millis();

    // Telemetry fast path: keep the 1Hz cadence live without a heartbeat
    // row per sample.
    if telemetry
        && monitor.upside_down == 0
        && requested == UP
        && let Some(previous) = heartbeats::latest(&state.pool, monitor.id)
            .await
            .ok()
            .flatten()
    {
        // Node: max(1, min(30, interval / 3)) seconds.
        let spacing_ms = (monitor.interval / 3).clamp(1, 30) * 1000;
        let fresh = heartbeats::millis_since(&previous.time)
            .map(|ms| ms < spacing_ms)
            .unwrap_or(false);
        if previous.status == UP && fresh {
            let metrics_value = metrics_value.expect("telemetry implies metrics");
            let sample_time = metrics::resolve_sample_time(metrics_value.get("sampledAt"), now_ms)
                .unwrap_or_else(|| metrics::sql_time_millis(now_ms));
            return match state
                .metrics
                .store_with_len(
                    monitor.id,
                    &sample_time,
                    metrics_value,
                    true,
                    Some(body_len),
                )
                .await
            {
                Ok(()) => {
                    // The cache now owns the sample; borrow it instead of
                    // keeping a second 15-64 KB copy for the mute check.
                    if let Some((_, sample)) = state.metrics.sample(monitor.id) {
                        note_sample(&state, &monitor, &sample).await;
                    }
                    state.metrics.evaluate_alerts_async(&monitor);
                    Json(json!({ "ok": true })).into_response()
                }
                Err(error) => store_failed(&monitor, "Metrics dropped", &error),
            };
        }
    }

    match state
        .engine
        .record_heartbeat(&monitor, requested, ping, &msg, explicit_down)
        .await
    {
        Ok(beat) => {
            if let Some(error) = &body_error {
                return bad_request(&format!("Heartbeat recorded, metrics dropped: {error}"));
            }
            let Some(metrics_value) = metrics_value else {
                return Json(json!({ "ok": true })).into_response();
            };
            let sample_time = metrics::resolve_sample_time(metrics_value.get("sampledAt"), now_ms)
                .unwrap_or_else(|| beat.beat.time.clone());
            match state
                .metrics
                .store_with_len(
                    monitor.id,
                    &sample_time,
                    metrics_value,
                    telemetry,
                    Some(body_len),
                )
                .await
            {
                Ok(()) => {
                    if let Some((_, sample)) = state.metrics.sample(monitor.id) {
                        note_sample(&state, &monitor, &sample).await;
                    }
                    state.metrics.evaluate_alerts_async(&monitor);
                    Json(json!({ "ok": true })).into_response()
                }
                Err(error) => store_failed(&monitor, "Heartbeat recorded, metrics dropped", &error),
            }
        }
        Err(error) => {
            tracing::error!("push: record heartbeat for {}: {error}", monitor.name);
            unavailable("Heartbeat not recorded: storage unavailable, retry later.")
        }
    }
}

/// A stored sample can end a mute: a newly failing disk or a newly full
/// mount on a muted server is a new problem. The end is announced, since
/// SMART (and a disk with no threshold) has no alert of its own. Best
/// effort; never fails the push.
async fn note_sample(state: &AppState, monitor: &Monitor, sample: &Value) {
    match crate::mutes::on_sample(
        &state.pool,
        monitor.id,
        sample,
        monitor.metric_disk_threshold,
    )
    .await
    {
        Ok(crate::mutes::SampleChange::None) => {}
        Ok(crate::mutes::SampleChange::Shrunk) => state.events.invalidate(),
        Ok(crate::mutes::SampleChange::Ended(reason)) => {
            state.events.invalidate();
            let group = crate::notify::group_path(&state.pool, monitor.parent).await;
            let message = format!(
                "[🔴 MUTE ENDED] [{}] [{}]\n[{reason}]",
                group.as_deref().unwrap_or("Ungrouped"),
                monitor.name
            );
            crate::notify::dispatch_message(
                &state.pool,
                &state.metrics.client,
                monitor.id,
                message,
            )
            .await;
        }
        Err(error) => tracing::error!("push: mute update for {}: {error}", monitor.name),
    }
}

/// Map a metrics store failure: payload problems are permanent (400),
/// storage problems transient (503).
fn store_failed(monitor: &Monitor, prefix: &str, error: &StoreError) -> Response {
    match error {
        StoreError::Invalid(message) => bad_request(&format!("{prefix}: {message}")),
        StoreError::Storage(message) => {
            tracing::error!("push: store metrics for {}: {message}", monitor.name);
            unavailable(&format!("{prefix}: storage unavailable, retry later."))
        }
    }
}

/// Node parity: every handler error that is not a storage failure answers
/// 404 with `{ok:false,msg}`.
fn not_found(message: &str) -> Response {
    (
        StatusCode::NOT_FOUND,
        Json(json!({ "ok": false, "msg": message })),
    )
        .into_response()
}

/// Storage failures answer 503 with a jittered `Retry-After` (seconds).
fn unavailable(message: &str) -> Response {
    let retry_after = rand::random_range(RETRY_AFTER_SECS);
    let mut response = (
        StatusCode::SERVICE_UNAVAILABLE,
        Json(json!({ "ok": false, "msg": message })),
    )
        .into_response();
    response
        .headers_mut()
        .insert(header::RETRY_AFTER, HeaderValue::from(retry_after));
    response
}

/// Payload problems answer 400; the heartbeat, when one was recorded, stays.
fn bad_request(message: &str) -> Response {
    (
        StatusCode::BAD_REQUEST,
        Json(json!({ "ok": false, "msg": message })),
    )
        .into_response()
}

/// Decode a request body by its `Content-Encoding`.
///
/// The agent may gzip its JSON; the byte-for-byte contract (and every
/// existing sender) stays identity. Anything else is rejected rather than
/// parsed as if it were plain JSON.
#[allow(clippy::result_large_err)]
fn decoded_body(headers: &HeaderMap, body: Bytes) -> Result<Bytes, Response> {
    let Some(encoding) = headers.get(header::CONTENT_ENCODING) else {
        return Ok(body);
    };
    let encoding = encoding.to_str().unwrap_or("").trim().to_ascii_lowercase();
    match encoding.as_str() {
        "" | "identity" => Ok(body),
        "gzip" | "x-gzip" => gunzip(&body),
        other => Err(bad_request(&format!(
            "unsupported Content-Encoding \"{other}\"; send identity or gzip"
        ))),
    }
}

/// Decompress a gzip body under the transport cap.
///
/// `take(cap + 1)` bounds the output itself, so a gzip bomb stops after
/// reading one byte past the limit instead of expanding in memory; the
/// extra byte is what distinguishes "exactly at the cap" from "over it".
#[allow(clippy::result_large_err)]
fn gunzip(body: &[u8]) -> Result<Bytes, Response> {
    if body.is_empty() {
        return Ok(Bytes::new());
    }
    let mut decoded = Vec::new();
    let mut decoder = GzDecoder::new(body).take(MAX_BODY_BYTES as u64 + 1);
    match decoder.read_to_end(&mut decoded) {
        Ok(_) if decoded.len() > MAX_BODY_BYTES => Err(payload_too_large(&format!(
            "Decompressed body exceeds {MAX_BODY_BYTES} bytes."
        ))),
        Ok(_) => Ok(Bytes::from(decoded)),
        Err(error) => Err(bad_request(&format!("body is not valid gzip: {error}"))),
    }
}

/// A gzip bomb answers 413 like any other oversize payload.
fn payload_too_large(message: &str) -> Response {
    (
        StatusCode::PAYLOAD_TOO_LARGE,
        Json(json!({ "ok": false, "msg": message })),
    )
        .into_response()
}

#[cfg(test)]
mod tests {
    use super::*;
    use flate2::Compression;
    use flate2::write::GzEncoder;
    use std::io::Write;

    fn gzip(data: &[u8]) -> Bytes {
        let mut encoder = GzEncoder::new(Vec::new(), Compression::fast());
        encoder.write_all(data).unwrap();
        Bytes::from(encoder.finish().unwrap())
    }

    fn encoded(encoding: &str) -> HeaderMap {
        let mut headers = HeaderMap::new();
        headers.insert(header::CONTENT_ENCODING, encoding.parse().unwrap());
        headers
    }

    #[test]
    fn decoded_body_handles_plain_gzip_cap_and_errors() {
        let payload = br#"{"metrics":{"cpu":{"percent":42}}}"#;
        assert_eq!(
            &decoded_body(&encoded("gzip"), gzip(payload)).unwrap()[..],
            payload
        );

        let plain = Bytes::from_static(payload);
        assert_eq!(
            decoded_body(&HeaderMap::new(), plain.clone()).unwrap(),
            plain
        );
        assert_eq!(
            decoded_body(&encoded("identity"), plain.clone()).unwrap(),
            plain
        );

        let at_cap = decoded_body(&encoded("gzip"), gzip(&vec![b'x'; MAX_BODY_BYTES])).unwrap();
        assert_eq!(at_cap.len(), MAX_BODY_BYTES);

        let bomb = gzip(&vec![b' '; MAX_BODY_BYTES + 1]);
        assert!(bomb.len() < 2048);
        assert_eq!(
            decoded_body(&encoded("gzip"), bomb).unwrap_err().status(),
            StatusCode::PAYLOAD_TOO_LARGE
        );
        assert_eq!(
            decoded_body(&encoded("gzip"), Bytes::from_static(b"not gzip"))
                .unwrap_err()
                .status(),
            StatusCode::BAD_REQUEST
        );
        assert_eq!(
            decoded_body(&encoded("br"), Bytes::from_static(b"x"))
                .unwrap_err()
                .status(),
            StatusCode::BAD_REQUEST
        );
    }
}
