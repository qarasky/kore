"use client";

import { useEffect, useRef, useState } from "react";

import { isCalm } from "@/lib/motion";

/** Pointer moves arrive dozens of times a second; one sample this often is plenty. */
const MOVE_SAMPLE_MS = 500;

/**
 * True after five minutes without input: a wall screen nobody is touching.
 * Non-essential motion switches off; any input switches it back on.
 *
 * `pointermove` is throttled (it fires continuously while a mouse drifts
 * across the screen) and the idle check skips hidden tabs, where nothing can
 * be seen anyway.
 */
export function useIdleCalm(): boolean {
    const [calm, setCalm] = useState(false);
    const lastInput = useRef(Date.now());
    const lastMove = useRef(0);
    const calmRef = useRef(false);

    useEffect(() => {
        const onInput = (event: Event) => {
            if (event.type === "pointermove") {
                const at = Date.now();
                if (at - lastMove.current < MOVE_SAMPLE_MS) {
                    return;
                }
                lastMove.current = at;
            }
            lastInput.current = Date.now();
            if (calmRef.current) {
                calmRef.current = false;
                setCalm(false);
            }
        };
        const events = ["pointermove", "pointerdown", "keydown", "wheel", "touchstart"] as const;
        for (const name of events) {
            window.addEventListener(name, onInput, { passive: true });
        }
        const timer = window.setInterval(() => {
            if (document.hidden) {
                return;
            }
            const next = isCalm(lastInput.current, Date.now());
            if (next !== calmRef.current) {
                calmRef.current = next;
                setCalm(next);
            }
        }, 15_000);
        return () => {
            for (const name of events) {
                window.removeEventListener(name, onInput);
            }
            window.clearInterval(timer);
        };
    }, []);

    return calm;
}
