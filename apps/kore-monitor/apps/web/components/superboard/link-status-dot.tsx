"use client";

import { StatusDot, type Status } from "@qarasky/kore-ui";

import { linkTone } from "@/lib/links";

/** Link tone -> kore-ui StatusDot state. */
const LINK_DOT: Record<ReturnType<typeof linkTone>, Status> = {
    up: "up",
    bad: "down",
    pending: "warn",
    maintenance: "maint",
    neutral: "off",
};

/**
 * Status mark for a monitor status, shared with the card chips. Decorative: the
 * name or a word goes with it.
 *
 * Its own module so the fleet card does not pull in the website-link dialog
 * with every chip it draws.
 */
export function LinkStatusDot({ status }: { status: number }) {
    return <StatusDot status={LINK_DOT[linkTone(status)]} aria-hidden="true" className="shrink-0" />;
}
