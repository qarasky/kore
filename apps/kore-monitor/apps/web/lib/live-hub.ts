import { ApiError } from "./api";
import { watchLive } from "./live-stream";
import type { LiveEvent } from "./monitor-types";

/**
 * One live stream per tab, shared by every view that wants updates.
 *
 * The backend caps SSE streams per token (8), and each stream costs a
 * snapshot on every reconnect. Views used to open their own stream — the
 * monitor detail view opened a second one next to the table's — so the hub
 * multiplexes them: the first subscriber opens the stream, the last one to
 * leave closes it, and events and errors fan out to everyone.
 *
 * Mounting is coalesced: a page that mounts the roster provider and a metrics
 * view in the same commit asks for one stream with the right `metrics` flag,
 * instead of opening one without metrics and immediately reopening it with
 * them. A stream that is only needed for heartbeats is downgraded back to
 * `?metrics=0` a few seconds after the last metrics subscriber leaves, so
 * navigating away from /servers stops parsing 1 Hz samples.
 *
 * Snapshots: on `ready`/`invalidate`/reconnect the stream's snapshot runs
 * every subscriber's snapshot in parallel (under watchLive's deadline and
 * coalescing). A subscriber that joins an already-open stream runs its own
 * snapshot once, immediately — and that snapshot is aborted if the view
 * leaves before it answers.
 */

export interface LiveSubscriber {
    /** Whether this subscriber needs `metrics` events (default true). */
    metrics?: boolean;
    snapshot: (signal?: AbortSignal) => Promise<void>;
    /** The stream (re)connected and its snapshot is current. */
    ready?: () => void;
    /** Backup agents or runs changed (a `backups` event). */
    backups?: () => void;
    event: (event: LiveEvent) => void;
    error: (error: Error) => void;
}

/** Deadline for a late joiner's own first snapshot. */
const JOIN_SNAPSHOT_TIMEOUT_MS = 15_000;

/** How long a metrics-free stream is kept after the last metrics subscriber leaves. */
const DEFAULT_METRICS_DOWNGRADE_MS = 3_000;

const subscribers = new Set<LiveSubscriber>();
const resyncListeners = new Set<() => void>();
let stopStream: (() => void) | null = null;
let streamHasMetrics = false;
let openScheduled = false;
let downgradeTimer: ReturnType<typeof setTimeout> | null = null;
let metricsDowngradeMs = DEFAULT_METRICS_DOWNGRADE_MS;

function wantsMetrics(): boolean {
    for (const subscriber of subscribers) {
        if (subscriber.metrics !== false) {
            return true;
        }
    }
    return false;
}

function cancelDowngrade(): void {
    if (downgradeTimer !== null) {
        clearTimeout(downgradeTimer);
        downgradeTimer = null;
    }
}

function open(): void {
    cancelDowngrade();
    streamHasMetrics = wantsMetrics();
    stopStream = watchLive({
        metrics: streamHasMetrics,
        snapshot: async (signal) => {
            for (const listener of resyncListeners) {
                listener();
            }
            // Wait for every snapshot before reporting, so a failing one does
            // not end the coalescing window while the others still run.
            const results = await Promise.allSettled([...subscribers].map((subscriber) => subscriber.snapshot(signal)));
            const failed = results.find((result) => result.status === "rejected");
            if (failed) {
                throw failed.reason;
            }
        },
        ready: () => {
            for (const subscriber of [...subscribers]) {
                subscriber.ready?.();
            }
        },
        backups: () => {
            for (const subscriber of [...subscribers]) {
                subscriber.backups?.();
            }
        },
        event: (event) => {
            for (const subscriber of [...subscribers]) {
                if (event.type === "metrics" && subscriber.metrics === false) {
                    continue;
                }
                subscriber.event(event);
            }
        },
        error: (error) => {
            if (error instanceof ApiError && (error.status === 401 || error.status === 403)) {
                // watchLive has stopped itself; let the next subscriber (after
                // a new token is entered) open a fresh stream.
                stopStream = null;
            }
            for (const subscriber of [...subscribers]) {
                subscriber.error(error);
            }
        },
    });
}

/**
 * Open after the current commit settles, so sibling mounts share one stream
 * and one snapshot. Two views on /servers (the roster and the metrics hook)
 * mount together; opening on the first of them used to cost a stream without
 * metrics, then an immediate close and reopen with them.
 */
function scheduleOpen(): void {
    if (openScheduled) {
        return;
    }
    openScheduled = true;
    queueMicrotask(() => {
        openScheduled = false;
        if (subscribers.size === 0 || stopStream) {
            return;
        }
        open();
    });
}

function close(): void {
    stopStream?.();
    stopStream = null;
}

/** Downgrade once nothing needs `metrics` any more, unless someone rejoins first. */
function scheduleDowngrade(): void {
    if (downgradeTimer !== null || !streamHasMetrics || wantsMetrics()) {
        return;
    }
    downgradeTimer = setTimeout(() => {
        downgradeTimer = null;
        if (stopStream === null || wantsMetrics() || subscribers.size === 0) {
            return;
        }
        close();
        scheduleOpen();
    }, metricsDowngradeMs);
}

/**
 * Join the tab's live stream.
 * @param subscriber Snapshot, event and error callbacks
 * @returns Leave the stream (closes it when nobody is left)
 */
export function subscribeLive(subscriber: LiveSubscriber): () => void {
    subscribers.add(subscriber);
    if (subscriber.metrics !== false) {
        cancelDowngrade();
    }
    let lateAbort: AbortController | null = null;
    let lateDeadline: ReturnType<typeof setTimeout> | null = null;
    let lateSettled = true;
    if (!stopStream) {
        scheduleOpen();
    } else if (subscriber.metrics !== false && !streamHasMetrics) {
        // The open stream filters metrics out server-side; reopen with them.
        // The reconnect snapshots everyone, the newcomer included.
        close();
        scheduleOpen();
    } else {
        lateAbort = new AbortController();
        lateSettled = false;
        const abort = lateAbort;
        lateDeadline = setTimeout(() => abort.abort(new Error("Snapshot timed out")), JOIN_SNAPSHOT_TIMEOUT_MS);
        void Promise.resolve()
            .then(() => subscriber.snapshot(abort.signal))
            .catch((error) => {
                if (subscribers.has(subscriber)) {
                    subscriber.error(error instanceof Error ? error : new Error("Snapshot failed"));
                }
            })
            .finally(() => {
                lateSettled = true;
                if (lateDeadline !== null) {
                    clearTimeout(lateDeadline);
                    lateDeadline = null;
                }
            });
    }

    let left = false;
    return () => {
        if (left) {
            return;
        }
        left = true;
        subscribers.delete(subscriber);
        // A view that leaves while its own first read is still in flight must
        // not keep the request (or its deadline) alive.
        if (!lateSettled && lateAbort && !lateAbort.signal.aborted) {
            lateAbort.abort(new Error("Subscriber left"));
        }
        if (lateDeadline !== null) {
            clearTimeout(lateDeadline);
            lateDeadline = null;
        }
        if (subscribers.size === 0) {
            cancelDowngrade();
            close();
            return;
        }
        if (!wantsMetrics()) {
            scheduleDowngrade();
        }
    };
}

/**
 * Be told whenever the stream (re)synchronises: on connect, reconnect and
 * `invalidate`. Used to piggyback cheap checks (a new deploy) on moments
 * when the connection was just re-established.
 * @returns Unsubscribe
 */
export function onLiveResync(listener: () => void): () => void {
    resyncListeners.add(listener);
    return () => resyncListeners.delete(listener);
}

/** Test hook: how many views share the stream, and whether it is open. */
export function liveHubState(): { subscribers: number; open: boolean; metrics: boolean } {
    return { subscribers: subscribers.size, open: stopStream !== null, metrics: streamHasMetrics };
}

/** Test hook: shorten (or restore) the delay before a stream drops metrics. */
export function setLiveMetricsDowngradeMs(ms: number): void {
    metricsDowngradeMs = ms;
}
