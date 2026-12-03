"use client";

import { useState } from "react";
import { Button, Dialog, DialogBody, DialogContent, DialogFooter, Field, Input } from "@qarasky/kore-ui";
import type { MonitorSummary } from "@/lib/monitor-types";
import { updateMonitor } from "@/lib/monitors-api";
import { cleanMonitorName } from "@/lib/fleet-presentation";

/**
 * Rename dialog for a server card. The name edited here is the monitor's
 * display name (the card title prefers it over the agent-reported
 * hostname); hostnames themselves stay agent-owned and read-only.
 *
 * Saving PATCHes the monitor. The server broadcasts an invalidate and
 * every connected board resnapshots, so no local roster surgery is
 * needed — the dialog just closes and the new name lands.
 *
 * Its own module so the board loads it when the menu item is chosen, not
 * with the cards.
 */
export function RenameDialog({
    monitor,
    currentName,
    onClose,
}: {
    monitor: MonitorSummary;
    currentName: string;
    onClose: () => void;
}) {
    const [name, setName] = useState(currentName);
    const [saving, setSaving] = useState(false);
    const [error, setError] = useState<string | null>(null);

    async function save(e?: { preventDefault: () => void }) {
        e?.preventDefault();
        const next = cleanMonitorName(name);
        if (!next) {
            setError("Enter a name.");
            return;
        }
        if (next === currentName) {
            onClose();
            return;
        }
        setSaving(true);
        setError(null);
        try {
            await updateMonitor(monitor.id, { name: next });
            onClose();
        } catch (err) {
            setError(err instanceof Error ? err.message : "Couldn't rename the server. Try again.");
            setSaving(false);
        }
    }

    return (
        <Dialog
            open
            onOpenChange={(open) => {
                if (!open && !saving) {
                    onClose();
                }
            }}
        >
            <DialogContent
                size="sm"
                title={`Rename “${currentName}”`}
                description="Card titles prefer this over the agent-reported hostname."
            >
                <form className="flex min-h-0 flex-col" onSubmit={(e) => void save(e)}>
                    <DialogBody>
                        <Field label="Display name" error={error}>
                            <Input
                                value={name}
                                onChange={(e) => setName(e.target.value)}
                                disabled={saving}
                                maxLength={255}
                                autoFocus
                                autoComplete="off"
                            />
                        </Field>
                    </DialogBody>
                    <DialogFooter>
                        <Button disabled={saving} onClick={onClose}>
                            Cancel
                        </Button>
                        <Button type="submit" variant="primary" loading={saving}>
                            {saving ? "Saving…" : "Save"}
                        </Button>
                    </DialogFooter>
                </form>
            </DialogContent>
        </Dialog>
    );
}
