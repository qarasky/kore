/**
 * One clock for every relative-time label on the page.
 *
 * A board holds dozens of labels ("12s ago", "muted 2d ago") that all ask the
 * same question: what time is it? Each used to own a `setInterval`, so a wall
 * of cards meant a wall of timers, all waking every second. This store keeps
 * one timer, at the finest cadence any subscriber asked for, and notifies each
 * subscriber at its own cadence. While the tab is hidden nothing runs; on
 * becoming visible every label catches up at once.
 *
 * The store is framework-free so the hook (`use-clock`) can stay thin and the
 * maths stays testable.
 */

interface ClockSubscription {
    /** Minimum gap between notifications, in milliseconds. */
    intervalMs: number;
    /** When this subscriber was last notified. */
    at: number;
    notify: () => void;
}

const subscribers = new Set<ClockSubscription>();
/** The clock as of the last tick (a cached snapshot, not `Date.now()` per call). */
let current = Date.now();
let timer: ReturnType<typeof setTimeout> | null = null;
let watchingVisibility = false;

function intervalFor(subscriber: ClockSubscription): number {
    return Math.max(250, Math.min(subscriber.intervalMs, 60_000));
}

function nextInterval(): number {
    let min = Infinity;
    for (const subscriber of subscribers) {
        min = Math.min(min, intervalFor(subscriber));
    }
    return min;
}

function clearTimer(): void {
    if (timer !== null) {
        clearTimeout(timer);
        timer = null;
    }
}

function hidden(): boolean {
    return typeof document !== "undefined" && document.hidden;
}

function schedule(): void {
    clearTimer();
    const interval = nextInterval();
    if (!Number.isFinite(interval) || subscribers.size === 0 || hidden()) {
        return;
    }
    timer = setTimeout(tick, interval);
}

function tick(): void {
    timer = null;
    current = Date.now();
    for (const subscriber of [...subscribers]) {
        if (current - subscriber.at >= intervalFor(subscriber) - 50) {
            subscriber.at = current;
            subscriber.notify();
        }
    }
    schedule();
}

/** Notify everyone now: the tab came back and every label is stale. */
function catchUp(): void {
    current = Date.now();
    for (const subscriber of [...subscribers]) {
        subscriber.at = current;
        subscriber.notify();
    }
    schedule();
}

function onVisibility(): void {
    if (!hidden()) {
        catchUp();
    } else {
        clearTimer();
    }
}

function watchVisibility(): void {
    if (watchingVisibility || typeof document === "undefined") {
        return;
    }
    watchingVisibility = true;
    document.addEventListener("visibilitychange", onVisibility);
}

function unwatchVisibility(): void {
    if (!watchingVisibility || typeof document === "undefined") {
        return;
    }
    watchingVisibility = false;
    document.removeEventListener("visibilitychange", onVisibility);
}

/**
 * The current time in epoch milliseconds, cached between ticks.
 * @returns The last tick's time, or module-load time before the first tick
 */
export function clockNow(): number {
    return current;
}

/**
 * Ask for a time that refreshes every `intervalMs` while the tab is visible.
 * @param intervalMs How often this subscriber wants a notification
 * @param notify Called when the subscriber's next tick is due
 * @returns Unsubscribe (the timer stops when the last subscriber leaves)
 */
export function subscribeClock(intervalMs: number, notify: () => void): () => void {
    if (subscribers.size === 0) {
        // A fresh clock for the first subscriber: don't hand it a snapshot
        // older than the last time the module was used.
        current = Date.now();
    }
    const subscriber: ClockSubscription = { intervalMs, at: Date.now(), notify };
    subscribers.add(subscriber);
    watchVisibility();
    schedule();
    return () => {
        subscribers.delete(subscriber);
        if (subscribers.size === 0) {
            clearTimer();
            unwatchVisibility();
            return;
        }
        schedule();
    };
}

/** Test hook: how many labels share the clock. */
export function clockSubscriberCount(): number {
    return subscribers.size;
}
