"use client";

import { useCommandShortcut } from "@qarasky/kore-ui";
import dynamic from "next/dynamic";
import { usePathname, useRouter } from "next/navigation";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";

import { useBoardData } from "@/components/board/board-data";

import { buildCommands, type Command as PaletteCommand, type CommandGroup } from "@/lib/commands";
import type { Me } from "@/lib/me";
import { endSession } from "@/lib/sso";
import { SIGN_IN_PATH } from "@/lib/session";

/** Window event the top bar's search button sends to open the palette. */
export const OPEN_PALETTE_EVENT = "flatline:command-palette";

/** Open the palette from anywhere (the top bar's search button). */
export function openCommandPalette(): void {
    window.dispatchEvent(new Event(OPEN_PALETTE_EVENT));
}

// The dialog (cmdk and its list) loads on the first open: a tab that never
// presses ⌘K never downloads or renders it.
const CommandPaletteDialog = dynamic(
    () => import("@/components/command-palette-dialog").then((module) => module.CommandPaletteDialog),
    { ssr: false }
);

const NO_GROUPS: CommandGroup[] = [];

/**
 * ⌘K / Ctrl+K: jump to any section, monitor or server, or run a main
 * action. Works from anywhere in the admin area, text fields included, but
 * never opens over another dialog.
 *
 * This component stays tiny: the shortcut listener and the open state live
 * here, and the command list is only built while the palette is open.
 */
export function CommandPalette({ me }: { me: Me }) {
    const router = useRouter();
    const pathname = usePathname();
    const { monitors } = useBoardData();
    const [open, setOpen] = useState(false);
    const [everOpened, setEverOpened] = useState(false);

    const openPalette = useCallback(() => {
        setEverOpened(true);
        setOpen(true);
    }, []);
    useCommandShortcut(openPalette);

    // Rebuilding every monitor row is only worth it while the list is on
    // screen; a closed palette keeps the last list for its closing animation.
    const built = useMemo(() => (open ? buildCommands(monitors, me) : null), [open, monitors, me]);
    const lastGroups = useRef<CommandGroup[]>(NO_GROUPS);
    if (built) {
        lastGroups.current = built;
    }
    const groups = built ?? lastGroups.current;

    const run = useCallback(
        async (command: PaletteCommand) => {
            setOpen(false);
            if (command.id === "sign-out") {
                const providerLogout = await endSession();
                if (providerLogout) {
                    window.location.assign(providerLogout);
                    return;
                }
                router.replace(SIGN_IN_PATH);
                router.refresh();
                return;
            }
            router.push(command.href);
        },
        [router]
    );

    const paletteGroups = useMemo(
        () =>
            groups.map((group) => ({
                heading: group.heading,
                commands: group.commands.map((command) => ({
                    id: command.id,
                    label: command.label,
                    description: group.heading !== "Actions" && command.keywords[0] ? command.keywords[0] : undefined,
                    keywords: command.keywords,
                    onSelect: () => void run(command),
                })),
            })),
        [groups, run]
    );

    useEffect(() => {
        function onOpen() {
            openPalette();
        }
        window.addEventListener(OPEN_PALETTE_EVENT, onOpen);
        return () => window.removeEventListener(OPEN_PALETTE_EVENT, onOpen);
    }, [openPalette]);

    // A navigation closes it.
    useEffect(() => setOpen(false), [pathname]);

    if (!everOpened) {
        return null;
    }
    return <CommandPaletteDialog open={open} onOpenChange={setOpen} groups={paletteGroups} />;
}
