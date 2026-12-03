//! Live event fan-out for SSE.
//!
//! Process-local broadcast with bounded streams, mirroring the Node
//! backend's rules: at most 8 streams per token and 128 in total, and a
//! slow client is dropped rather than queued (the broadcast receiver lag
//! error is the backpressure signal).
//!
//! Events are serialized once at publish time and broadcast as a shared
//! [`LiveEvent`]: every subscriber used to deep-clone the JSON value (up to
//! 64 KB for a metrics sample) and re-serialize it, once per open stream.
//!
//! Control events (`invalidate`, `heartbeat`, `backups`) and 1 Hz metrics
//! samples travel on separate rings. A metrics sample is up to 64 KB; with
//! one ring sized for the control traffic, a briefly stalled dashboard kept
//! thousands of dead samples (tens to hundreds of MB) pinned in memory.
//! Metrics get a short bounded ring (a slow metrics consumer is dropped and
//! the client reconnects), while control events — which trigger an immediate
//! snapshot — keep the longer history that hides a short stall.

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use serde_json::Value;
use tokio::sync::broadcast;

/// Per-token stream cap, same as the Node backend.
const MAX_PER_KEY: usize = 8;
/// Instance-wide stream cap.
const MAX_TOTAL: usize = 128;
/// Control-event ring. At 100 agents pushing 1 Hz heartbeats plus
/// invalidations, 2048 slots are roughly 20 s of slack.
const CONTROL_CAPACITY: usize = 2048;
/// Metrics ring. Each slot holds one 64 KB sample at worst, so 256 slots
/// bound the pinned payloads at ~16 MB instead of the ~260 MB a 4096-slot
/// ring could retain. A metrics consumer is allowed a few seconds of lag;
/// past it, the stream is closed and the dashboard resyncs from a snapshot.
const METRICS_CAPACITY: usize = 256;

/// One published event, serialized once and shared by every subscriber.
#[derive(Debug)]
pub struct LiveEvent {
    /// The event's `type` field (`invalidate`, `heartbeat`, `metrics`, ...).
    kind: String,
    /// The serialized JSON, exactly what goes into the SSE `data:` line.
    data: Arc<str>,
}

impl LiveEvent {
    fn new(event: &Value) -> Self {
        Self {
            kind: event
                .get("type")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
            data: Arc::from(event.to_string()),
        }
    }

    /// The event's `type` field; empty when it had none.
    pub fn kind(&self) -> &str {
        &self.kind
    }

    /// The serialized JSON payload.
    pub fn data(&self) -> &str {
        &self.data
    }

    /// Parse the payload back into JSON (tests and diagnostics; the stream
    /// forwards [`data`](Self::data) untouched).
    pub fn json(&self) -> Value {
        serde_json::from_str(&self.data).unwrap_or(Value::Null)
    }
}

pub struct Events {
    control: broadcast::Sender<Arc<LiveEvent>>,
    metrics: broadcast::Sender<Arc<LiveEvent>>,
    counts: Mutex<HashMap<String, usize>>,
}

/// Holds one stream slot; dropping it (client disconnect, stream end)
/// releases the slot.
pub struct StreamGuard {
    events: Arc<Events>,
    key: String,
}

impl Drop for StreamGuard {
    fn drop(&mut self) {
        let mut counts = self.events.counts.lock().unwrap();
        if let Some(count) = counts.get_mut(&self.key) {
            *count -= 1;
            if *count == 0 {
                counts.remove(&self.key);
            }
        }
    }
}

/// Send on one ring, skipping serialization when nobody listens.
fn send(channel: &broadcast::Sender<Arc<LiveEvent>>, event: &Value) {
    if channel.receiver_count() == 0 {
        return;
    }
    let _ = channel.send(Arc::new(LiveEvent::new(event)));
}

impl Events {
    pub fn new() -> Arc<Self> {
        let (control, _) = broadcast::channel(CONTROL_CAPACITY);
        let (metrics, _) = broadcast::channel(METRICS_CAPACITY);
        Arc::new(Self {
            control,
            metrics,
            counts: Mutex::new(HashMap::new()),
        })
    }

    /// Whether any stream listens for control events.
    pub fn has_subscribers(&self) -> bool {
        self.control.receiver_count() > 0
    }

    /// Whether any stream asked for metrics samples.
    pub fn has_metrics_subscribers(&self) -> bool {
        self.metrics.receiver_count() > 0
    }

    /// Publish an event on the ring its type belongs to; no receivers is not
    /// an error.
    pub fn publish(&self, event: Value) {
        if event.get("type").and_then(Value::as_str) == Some("metrics") {
            send(&self.metrics, &event);
        } else {
            send(&self.control, &event);
        }
    }

    /// Build and publish a control event only when a stream would receive
    /// it. Hot paths use this so an unobserved event costs no `json!`.
    pub fn publish_lazy(&self, build: impl FnOnce() -> Value) {
        if !self.has_subscribers() {
            return;
        }
        send(&self.control, &build());
    }

    /// The metrics variant of [`publish_lazy`](Self::publish_lazy).
    pub fn publish_metrics_lazy(&self, build: impl FnOnce() -> Value) {
        if !self.has_metrics_subscribers() {
            return;
        }
        send(&self.metrics, &build());
    }

    /// Convenience for the most common event.
    pub fn invalidate(&self) {
        self.publish_lazy(|| serde_json::json!({ "type": "invalidate" }));
    }

    /// Control-event subscription.
    pub fn subscribe(&self) -> broadcast::Receiver<Arc<LiveEvent>> {
        self.control.subscribe()
    }

    /// Metrics subscription; only streams that asked for samples take it.
    pub fn subscribe_metrics(&self) -> broadcast::Receiver<Arc<LiveEvent>> {
        self.metrics.subscribe()
    }

    /// Reserve a stream slot, or None when a cap is hit (caller answers 429).
    pub fn try_open(self: &Arc<Self>, key: &str) -> Option<StreamGuard> {
        let mut counts = self.counts.lock().unwrap();
        let total: usize = counts.values().sum();
        let count = counts.get(key).copied().unwrap_or(0);

        if count >= MAX_PER_KEY || total >= MAX_TOTAL {
            return None;
        }

        counts.insert(key.to_string(), count + 1);
        Some(StreamGuard {
            events: Arc::clone(self),
            key: key.to_string(),
        })
    }

    /// Open stream count, for tests.
    #[cfg(test)]
    pub fn open_streams(&self) -> usize {
        self.counts.lock().unwrap().values().sum()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stream_limits_are_enforced_and_released() {
        let events = Events::new();

        let mut guards = Vec::new();
        for _ in 0..MAX_PER_KEY {
            guards.push(events.try_open("key-a").expect("within per-key cap"));
        }
        assert!(events.try_open("key-a").is_none(), "per-key cap must hold");

        // Hold the other key's guard: a temporary would release the slot
        // immediately and make the count assertion lie.
        let other = events.try_open("key-b").expect("other keys unaffected");
        assert_eq!(events.open_streams(), MAX_PER_KEY + 1);

        guards.pop();
        let reopened = events
            .try_open("key-a")
            .expect("dropped guard releases the slot");
        drop(reopened);
        drop(other);
        assert_eq!(events.open_streams(), MAX_PER_KEY - 1);
    }

    #[test]
    fn events_are_serialized_once_and_shared() {
        let events = Events::new();
        let mut first = events.subscribe_metrics();
        let mut second = events.subscribe_metrics();

        events.publish(serde_json::json!({ "type": "metrics", "monitorId": 7 }));
        let a = first.try_recv().unwrap();
        let b = second.try_recv().unwrap();
        assert!(
            Arc::ptr_eq(&a, &b),
            "subscribers share one serialized event"
        );
        assert_eq!(a.kind(), "metrics");
        assert_eq!(a.json()["monitorId"], 7);
        assert_eq!(a.data(), r#"{"monitorId":7,"type":"metrics"}"#);
    }

    #[test]
    fn metrics_and_control_events_use_separate_rings() {
        let events = Events::new();
        let mut control = events.subscribe();
        let mut metrics = events.subscribe_metrics();

        events.invalidate();
        events.publish(serde_json::json!({ "type": "metrics", "monitorId": 3 }));

        assert_eq!(control.try_recv().unwrap().kind(), "invalidate");
        assert!(
            control.try_recv().is_err(),
            "a metrics sample never reaches a control-only stream"
        );
        assert_eq!(metrics.try_recv().unwrap().kind(), "metrics");
        assert!(events.has_subscribers() && events.has_metrics_subscribers());
    }

    #[test]
    fn lazy_events_are_not_built_without_a_subscriber() {
        let events = Events::new();
        let mut built = false;
        events.publish_metrics_lazy(|| {
            built = true;
            serde_json::json!({ "type": "metrics" })
        });
        assert!(!built, "no metrics subscriber: nothing serialized");

        let mut receiver = events.subscribe_metrics();
        events.publish_metrics_lazy(|| {
            built = true;
            serde_json::json!({ "type": "metrics", "monitorId": 1 })
        });
        assert!(built);
        assert_eq!(receiver.try_recv().unwrap().json()["monitorId"], 1);
    }
}
