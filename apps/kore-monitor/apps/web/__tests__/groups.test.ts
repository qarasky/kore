import { describe, expect, it } from "vitest";

import type { MonitorSummary } from "@/lib/monitor-types";
import { descendantGroupIds, groupOptions, groupPath, groupPaths, subtreeMonitorCount } from "@/lib/groups";

function monitor(over: Partial<MonitorSummary>): MonitorSummary {
    return {
        id: 1,
        name: "m",
        type: "http",
        url: null,
        status: 1,
        ping: null,
        lastCheck: null,
        lastMessage: null,
        active: true,
        interval: 60,
        uptime24h: null,
        uptime7d: null,
        uptime30d: null,
        ...over,
    };
}

const roster = [
    monitor({ id: 1, name: "work", type: "group", parent: null }),
    monitor({ id: 2, name: "directory", type: "group", parent: 1 }),
    monitor({ id: 3, name: "api.example.com", parent: 2 }),
    monitor({ id: 4, name: "db-01", type: "push", parent: 1 }),
    monitor({ id: 5, name: "loose" }),
    // A broken chain: 6's parent is a monitor, not a group.
    monitor({ id: 6, name: "orphan-group", type: "group", parent: 3 }),
];

describe("group paths", () => {
    it("builds one path per group in a single walk", () => {
        const paths = groupPaths(roster);
        expect(paths.get(1)).toBe("work");
        expect(paths.get(2)).toBe("work / directory");
        // A parent that is not a group breaks the chain: the group keeps its own name.
        expect(paths.get(6)).toBe("orphan-group");
        expect(groupPath(roster, 2)).toBe("work / directory");
        expect(groupPath(roster, 3)).toBeNull();
        expect(groupPath(roster, null)).toBeNull();
    });

    it("lists picker options by full path and excludes a subtree", () => {
        const labels = groupOptions(roster).map((option) => option.label);
        expect(labels).toEqual(["orphan-group", "work", "work / directory"]);
        expect(groupOptions(roster, 1).map((option) => option.value)).toEqual(["6"]);
    });

    it("counts a subtree's monitors and groups", () => {
        expect(descendantGroupIds(roster, 1)).toEqual(new Set([1, 2]));
        expect(subtreeMonitorCount(roster, 1)).toBe(2);
    });
});
