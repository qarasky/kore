"use client";

import { useCallback, useEffect, useState, useSyncExternalStore } from "react";

import { useRenderedAt } from "@/components/board/board-data";
import { clockNow, subscribeClock } from "@/lib/clock";
import { sampleAgeMs } from "@/lib/fleet-presentation";

/**
 * A clock that ticks every `intervalMs` while the tab is visible.
 *
 * Every label on a page shares one timer through `lib/clock`, so a board with
 * fifty "12s ago" texts still wakes once per tick. The first render uses the
 * server's render time (from the board provider) so hydration matches; the
 * clock takes over right after. Unlike the board's clock it never stops for
 * Pause: freshness must keep counting.
 * @param intervalMs How often this label wants a new time
 * @returns The current time in epoch milliseconds
 */
export function useClock(intervalMs = 1000): number {
    const seeded = useRenderedAt();
    const subscribe = useCallback((notify: () => void) => subscribeClock(intervalMs, notify), [intervalMs]);
    return useSyncExternalStore(subscribe, clockNow, () => seeded || clockNow());
}

/**
 * A clock for an age label ("muted 45s ago", "last backup 2d ago"). Under a
 * minute the seconds matter and it ticks every second; past that the label
 * reads in minutes and hours, so it drops to a 15 s cadence and leaves the
 * shared timer alone.
 * @param value Timestamp the age is measured from, or null
 * @returns The current time in epoch milliseconds
 */
export function useAgeClock(value: string | null | undefined): number {
    const [intervalMs, setIntervalMs] = useState(1000);
    const now = useClock(intervalMs);
    const age = value ? sampleAgeMs(value, now) : Infinity;
    useEffect(() => {
        const next = age > 60_000 ? 15_000 : 1_000;
        setIntervalMs((current) => (current === next ? current : next));
    }, [age]);
    return now;
}
