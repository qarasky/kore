import { afterEach, describe, expect, it, vi } from "vitest";

import { clockNow, clockSubscriberCount, subscribeClock } from "@/lib/clock";

/** A document stub: the clock only reads `hidden` and binds one listener. */
function stubDocument(): void {
    vi.stubGlobal("document", {
        hidden: false,
        addEventListener: () => {},
        removeEventListener: () => {},
    });
}

describe("the shared clock", () => {
    afterEach(() => {
        vi.useRealTimers();
        vi.unstubAllGlobals();
    });

    it("notifies each label at its own cadence from a single timer", () => {
        vi.useFakeTimers();
        stubDocument();
        const fast = vi.fn();
        const slow = vi.fn();
        const stopFast = subscribeClock(1000, fast);
        const stopSlow = subscribeClock(10_000, slow);

        vi.advanceTimersByTime(30_000);
        expect(fast).toHaveBeenCalledTimes(30);
        expect(slow).toHaveBeenCalledTimes(3);
        expect(clockNow()).toBeGreaterThan(0);

        stopFast();
        stopSlow();
        expect(clockSubscriberCount()).toBe(0);
        // The last leaver stops the timer: nothing wakes the tab afterwards.
        vi.advanceTimersByTime(10_000);
        expect(fast).toHaveBeenCalledTimes(30);
        expect(slow).toHaveBeenCalledTimes(3);
    });

    it("does not tick while the tab is hidden", () => {
        vi.useFakeTimers();
        const hidden = vi.fn();
        const doc = { hidden: true, addEventListener: () => {}, removeEventListener: () => {} };
        vi.stubGlobal("document", doc);
        const stop = subscribeClock(1000, hidden);
        vi.advanceTimersByTime(5_000);
        expect(hidden).not.toHaveBeenCalled();
        stop();
    });
});
