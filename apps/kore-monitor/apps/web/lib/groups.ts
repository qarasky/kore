/**
 * Group-tree helpers shared by the monitor table, the group dialogs and the
 * monitor form's Group picker.
 *
 * The API stores a group as a monitor with `type: "group"` and children
 * pointing at it through `parent`. These helpers turn that flat list into
 * paths, subtree sets and picker options without duplicating the tree logic
 * that lives in components/Dashboard.tsx.
 *
 * `groupPath` called once per row rebuilt the group map every time (O(N²)
 * over a roster). Callers that need many paths build them once with
 * `groupPaths` and read the map.
 */

import type { MonitorSummary } from "./monitor-types";

/** How deep a parent chain is walked before giving up on a cycle. */
const MAX_DEPTH = 64;

/** Groups only, by id. */
export function groupMap(monitors: MonitorSummary[]): Map<number, MonitorSummary> {
    const groups = new Map<number, MonitorSummary>();
    for (const monitor of monitors) {
        if (monitor.type === "group") {
            groups.set(monitor.id, monitor);
        }
    }
    return groups;
}

/**
 * Full path of one group from a prebuilt group map.
 * @param groups Group monitors by id (see {@link groupMap})
 * @param id Group monitor id
 * @returns Path string, or null
 */
export function groupPathOf(groups: ReadonlyMap<number, MonitorSummary>, id: number | null | undefined): string | null {
    if (id == null) {
        return null;
    }
    const names: string[] = [];
    let cursor: number | null | undefined = id;
    for (let depth = 0; depth < MAX_DEPTH && cursor != null; depth++) {
        const group = groups.get(cursor);
        if (!group) {
            break;
        }
        names.unshift(group.name);
        cursor = group.parent;
    }
    return names.length ? names.join(" / ") : null;
}

/**
 * Full path of a group, outermost first: "work / directory.example".
 * `null` when the id is missing, not a group, or the chain is broken.
 * @param monitors Full roster
 * @param id Group monitor id
 * @returns Path string, or null
 */
export function groupPath(monitors: MonitorSummary[], id: number | null | undefined): string | null {
    if (id == null) {
        return null;
    }
    return groupPathOf(groupMap(monitors), id);
}

/**
 * Every group's full path, computed in one walk. Use this when a caller needs
 * paths for many monitors: `monitors.map(m => groupPath(monitors, m.parent))`
 * rebuilds the group map once per monitor.
 * @param monitors Full roster
 * @returns Group id to full path
 */
export function groupPaths(monitors: MonitorSummary[]): Map<number, string> {
    const groups = groupMap(monitors);
    const paths = new Map<number, string>();
    const resolve = (id: number, trail: Set<number>): string | null => {
        const cached = paths.get(id);
        if (cached !== undefined) {
            return cached;
        }
        const group = groups.get(id);
        if (!group || trail.has(id)) {
            return null;
        }
        trail.add(id);
        const parent = group.parent != null && group.parent !== id ? resolve(group.parent, trail) : null;
        trail.delete(id);
        const path = parent ? `${parent} / ${group.name}` : group.name;
        paths.set(id, path);
        return path;
    };
    for (const id of groups.keys()) {
        resolve(id, new Set());
    }
    return paths;
}

/**
 * A group plus every group nested inside it, including itself.
 * Used to keep a group out of its own "move to group" options.
 * @param monitors Full roster
 * @param id Group monitor id
 * @returns Ids of the subtree
 */
export function descendantGroupIds(monitors: MonitorSummary[], id: number): Set<number> {
    const children = new Map<number, number[]>();
    for (const monitor of monitors) {
        if (monitor.type !== "group" || monitor.parent == null) {
            continue;
        }
        const list = children.get(monitor.parent);
        if (list) {
            list.push(monitor.id);
        } else {
            children.set(monitor.parent, [monitor.id]);
        }
    }

    const seen = new Set<number>([id]);
    const stack = [id];
    while (stack.length) {
        const current = stack.pop() as number;
        for (const child of children.get(current) ?? []) {
            if (!seen.has(child)) {
                seen.add(child);
                stack.push(child);
            }
        }
    }
    return seen;
}

export interface GroupOption {
    value: string;
    label: string;
}

/**
 * Options for a Group picker: every group by full path, sorted, excluding a
 * subtree when a group is being edited (a group cannot move inside itself).
 * @param monitors Full roster
 * @param excludeSubtreeOf Group whose subtree must not appear
 * @returns Select options
 */
export function groupOptions(monitors: MonitorSummary[], excludeSubtreeOf?: number | null): GroupOption[] {
    const excluded = excludeSubtreeOf != null ? descendantGroupIds(monitors, excludeSubtreeOf) : new Set<number>();
    const paths = groupPaths(monitors);
    return monitors
        .filter((m) => m.type === "group" && !excluded.has(m.id))
        .map((m) => ({ value: String(m.id), label: paths.get(m.id) ?? m.name }))
        .sort((a, b) => a.label.localeCompare(b.label));
}

/**
 * Number of non-group monitors inside a group's whole subtree.
 * @param monitors Full roster
 * @param id Group monitor id
 * @returns Monitor count
 */
export function subtreeMonitorCount(monitors: MonitorSummary[], id: number): number {
    const subtree = descendantGroupIds(monitors, id);
    return monitors.filter((m) => m.type !== "group" && m.parent != null && subtree.has(m.parent)).length;
}

/**
 * Direct children of a group: groups and monitors alike.
 * @param monitors Full roster
 * @param id Group monitor id
 * @returns Child monitors
 */
export function directChildren(monitors: MonitorSummary[], id: number): MonitorSummary[] {
    return monitors.filter((m) => m.parent === id);
}
