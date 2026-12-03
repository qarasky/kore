"use client";

import { CommandPalette as KoreCommandPalette, type CommandGroupData } from "@qarasky/kore-ui";
import { memo } from "react";

/**
 * The heavy part of ⌘K: kore-ui's dialog, cmdk and the search list.
 *
 * Split out so the admin shell only pays for it after the first open. Before
 * that, `components/command-palette.tsx` keeps the tiny shortcut listener and
 * the build of the command list costs nothing.
 */
export const CommandPaletteDialog = memo(function CommandPaletteDialog({
    open,
    onOpenChange,
    groups,
}: {
    open: boolean;
    onOpenChange: (open: boolean) => void;
    groups: CommandGroupData[];
}) {
    return (
        <KoreCommandPalette
            open={open}
            onOpenChange={onOpenChange}
            shortcut={false}
            title="Search"
            placeholder="Jump to a monitor, server or section…"
            emptyText="Nothing matches."
            groups={groups}
        />
    );
});
