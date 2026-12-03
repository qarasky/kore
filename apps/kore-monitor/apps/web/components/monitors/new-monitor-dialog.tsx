"use client";

import { Dialog, DialogBody, DialogContent } from "@qarasky/kore-ui";

import type { NewMonitorPresets } from "@/lib/new-monitor-url";

import { MonitorForm } from "./monitor-form";

/** Create in a modal (Plane's pattern); edit happens in the peek or on the full page. */
export function NewMonitorDialog({
    presets,
    onClose,
    onSaved,
}: {
    presets: NewMonitorPresets | null;
    onClose: () => void;
    onSaved: (id: number) => void;
}) {
    return (
        <Dialog open={presets !== null} onOpenChange={(open) => !open && onClose()}>
            <DialogContent
                size="lg"
                title={presets?.type === "group" ? "New group" : "New monitor"}
                description="HTTP, ping and push monitors, and groups to organise them."
            >
                <DialogBody className="pb-5">
                    {presets ? <MonitorForm initial={presets} onSaved={onSaved} onCancel={onClose} /> : null}
                </DialogBody>
            </DialogContent>
        </Dialog>
    );
}
