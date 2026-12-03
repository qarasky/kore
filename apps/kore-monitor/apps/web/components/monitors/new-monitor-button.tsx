"use client";

import { Button } from "@qarasky/kore-ui";
import { Plus } from "lucide-react";

import { setNewMonitorParams } from "@/lib/new-monitor-url";

/**
 * The header's New monitor button.
 *
 * Its own module so the page that renders it does not pull in the monitor
 * form: the dialog (and the form) load on first open.
 */
export function NewMonitorButton() {
    return (
        <Button variant="primary" size="sm" onClick={() => setNewMonitorParams({})}>
            <Plus />
            New monitor
        </Button>
    );
}
