"use client";

import { useEffect } from "react";
import { MenuItem as KoreMenuItem, MenuSeparator, PointMenu, type MenuPoint } from "@qarasky/kore-ui";
import type { MonitorSummary } from "@/lib/monitor-types";

export interface MenuAnchor {
    point: MenuPoint;
    monitor: MonitorSummary;
}

export interface MenuItem {
    label: string;
    onSelect: () => void;
    /** Destructive actions read red and go last, after a separator. */
    danger?: boolean;
}

/**
 * Right-click / "More actions" menu for a server card: kore-ui's PointMenu,
 * opened at a point (the pointer, or the card's ⋯ button). The caller
 * supplies the items; the menu only handles anchoring and dismissal.
 *
 * Radix closes it on Escape and outside pointer; scroll and resize close it
 * too, since the anchor point would no longer match the card.
 */
export function ServerMenu({ anchor, items, onClose }: { anchor: MenuAnchor; items: MenuItem[]; onClose: () => void }) {
    useEffect(() => {
        const onDismiss = () => onClose();
        window.addEventListener("scroll", onDismiss, true);
        window.addEventListener("resize", onDismiss);
        return () => {
            window.removeEventListener("scroll", onDismiss, true);
            window.removeEventListener("resize", onDismiss);
        };
    }, [onClose]);

    const regular = items.filter((item) => !item.danger);
    const destructive = items.filter((item) => item.danger);
    const render = (item: MenuItem) => (
        <KoreMenuItem key={item.label} danger={item.danger} onSelect={() => item.onSelect()}>
            {item.label}
        </KoreMenuItem>
    );

    return (
        <PointMenu point={anchor.point} onClose={onClose} label={`Actions for ${anchor.monitor.name || "server"}`}>
            {regular.map(render)}
            {regular.length > 0 && destructive.length > 0 ? <MenuSeparator /> : null}
            {destructive.map(render)}
        </PointMenu>
    );
}
