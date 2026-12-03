"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import dynamic from "next/dynamic";
import { ArrowLeft, Monitor } from "lucide-react";
import { Alert, Button, Dialog, DialogBody, DialogContent, EmptyState } from "@qarasky/kore-ui";
import { ApiError } from "@/lib/api";
import type { BackupAgentSummary, LiveEvent, MonitorLinks, MonitorSummary } from "@/lib/monitor-types";
import {
    clearAgentWarnings,
    fetchAllBackupAgents,
    fetchAllMonitors,
    fetchBulkMonitorLinks,
    fetchLatestMetricsBulk,
    muteMonitor,
    unmuteMonitor,
} from "@/lib/monitors-api";
import { EventBatcher } from "@/lib/live-batch";
import { subscribeLive } from "@/lib/live-hub";
import { FleetCard, type FleetServer } from "./fleet-card";
import { ServerMenu, type MenuAnchor, type MenuItem } from "./server-menu";
import { agentWarningCounts, isPeakFresh, isSampleStale, matchGroups } from "@/lib/fleet-presentation";
import { groupBackupsByMonitor } from "@/lib/backup-card";
import { cardMute, coveredIds } from "@/lib/mute";
import { serialRefresh } from "@/lib/serial-refresh";
import { fleetPageSize } from "@/lib/fleet-layout";
import { api } from "@/lib/api";

// Secondary views and dialogs load on first use: a desk board that never opens
// the history or a menu must not download the charts, the kiosk or the forms.
const LoadHistory = dynamic(() => import("@/components/fleet/load-history").then((m) => m.LoadHistory), {
    ssr: false,
});
// The wall is a secondary view: its chunk loads only for the kiosk layout,
// not for the desk board's own route.
const KioskBoard = dynamic(() => import("./kiosk-board").then((m) => m.KioskBoard), { ssr: false });
const KioskSignIn = dynamic(() => import("./kiosk-sign-in").then((m) => m.KioskSignIn), { ssr: false });
const RenameDialog = dynamic(() => import("./rename-dialog").then((m) => m.RenameDialog), { ssr: false });
const WebsiteLinkDialog = dynamic(() => import("./website-links").then((m) => m.WebsiteLinkDialog), { ssr: false });

/** Minimum card footprint used to work out how many fit on the wall. */
const MIN_CARD_W = 340;
const MIN_CARD_H = 420;
const GAP = 8;

/**
 * Freshness tick for stale detection and the header counts. Cards only
 * re-render when their stale flag flips; the "12s ago" labels tick on their
 * own (FleetCard's SampleAge). The tightest freshness window is 5 s.
 */
const FRESHNESS_TICK_MS = 5_000;

/** How long the board stays paused after someone touches it. */
const IDLE_RESUME_MS = 30_000;

/**
 * Live events are queued and applied once per this window. Agents push one
 * metrics sample per server per second; one render per event would repaint
 * the whole wall for every host.
 */
const SUPERBOARD_BATCH_MS = 500;

/**
 * Parse an integer query parameter, clamped to a range.
 * @param params URL search params
 * @param key Parameter name
 * @param fallback Value when absent or invalid
 * @param min Lower bound
 * @param max Upper bound
 * @returns The clamped integer
 */
function intParam(params: URLSearchParams, key: string, fallback: number, min: number, max: number): number {
    const raw = params.get(key);
    if (raw === null || !/^[0-9]+$/.test(raw)) {
        return fallback;
    }
    return Math.max(min, Math.min(max, Number(raw)));
}

/**
 * Open monitors' metrics as board entries in one request.
 *
 * A null sample is not an error: it is exactly how the board discovers which
 * monitors are servers. Any transport failure propagates.
 * @param monitors Roster entries with metrics candidates
 * @param signal Cancels the bulk requests when the snapshot deadline fires
 * @returns One entry per monitor that has a sample
 */
async function toFleetServers(monitors: MonitorSummary[], signal?: AbortSignal): Promise<FleetServer[]> {
    if (monitors.length === 0) {
        return [];
    }

    const samples = {} as Record<
        number,
        { time: string; metrics: FleetServer["metrics"]; cpuPeak10m?: FleetServer["cpuPeak10m"] } | null
    >;
    const batches = Array.from({ length: Math.ceil(monitors.length / 200) }, (_, index) =>
        fetchLatestMetricsBulk(
            monitors.slice(index * 200, (index + 1) * 200).map((m) => m.id),
            signal
        )
    );
    for (const batch of await Promise.all(batches)) {
        Object.assign(samples, batch.samples);
    }
    const out: FleetServer[] = [];

    for (const monitor of monitors) {
        const sample = samples[monitor.id];
        if (sample) {
            out.push({ monitor, time: sample.time, metrics: sample.metrics, cpuPeak10m: sample.cpuPeak10m });
        }
    }

    return out;
}

/**
 * The board itself: data, live updates, the desk layout (fleet cards,
 * auto-pagination, menus) and the hand-off to the kiosk layout.
 *
 * When `filter` is set (a comma-separated group scope from the URL), only
 * servers whose parent group matches stay on the board, including live
 * arrivals. Unknown scopes match nothing rather than everything.
 */
function Superboard({
    kiosk,
    filter,
    onDisconnect,
}: {
    kiosk: boolean;
    filter: string | null;
    onDisconnect: () => void;
}) {
    const [servers, setServers] = useState<FleetServer[]>([]);
    // Backup agents by monitor id, kept beside the servers so live metric
    // updates never drop them. One listing for the whole board.
    const [backups, setBackups] = useState<Map<number, BackupAgentSummary[]>>(() => new Map());
    // Monitors an active mute covers, from the listing; every mute change
    // publishes invalidate, which reloads it.
    const [covered, setCovered] = useState<ReadonlySet<number>>(() => new Set());
    const [error, setError] = useState<string | null>(null);
    const [loaded, setLoaded] = useState(false);
    // The kiosk also needs the whole roster (its checks strip), the resolved
    // scope, and when the live stream last failed (it dims the wall).
    const [roster, setRoster] = useState<MonitorSummary[]>([]);
    const [scope, setScope] = useState<ReadonlySet<number> | null>(null);
    const [liveLostAt, setLiveLostAt] = useState<number | null>(null);

    const [page, setPage] = useState(0);
    const [paused, setPaused] = useState(false);
    const [layout, setLayout] = useState({ cols: 3, rows: 2 });
    const [visible, setVisible] = useState(() => !document.hidden);
    const [now, refreshFreshness] = useState(Date.now);
    const [historyId, setHistoryId] = useState<number | null>(null);
    const openHistory = useCallback((id: number) => setHistoryId(id), []);
    const closeHistory = useCallback(() => setHistoryId(null), []);
    const historyMonitor = servers.find((server) => server.monitor.id === historyId)?.monitor;
    // Custom right-click menu and the rename dialog it opens. Either open
    // pauses rotation like an open history dialog does.
    const [menu, setMenu] = useState<MenuAnchor | null>(null);
    const [renaming, setRenaming] = useState<{ monitor: MonitorSummary; name: string } | null>(null);
    const [linkServer, setLinkServer] = useState<MonitorSummary | null>(null);
    const openMenu = useCallback((point: MenuAnchor["point"], monitor: MonitorSummary) => {
        setMenu({ point, monitor });
    }, []);

    // Menu contents for the current anchor. "Clear agent warnings" only
    // appears while the card is showing one, so a clean card carries no
    // noise. Clearing acknowledges every agent counter on the server (the
    // agent has no control channel) and the invalidate resnapshots.
    const menuItems: MenuItem[] = useMemo(() => {
        if (!menu) {
            return [];
        }
        const server = servers.find((s) => s.monitor.id === menu.monitor.id);
        const items: MenuItem[] = [
            {
                label: "Rename…",
                onSelect: () => {
                    const name = server
                        ? server.monitor.name || server.metrics.host?.hostname || "Unnamed server"
                        : menu.monitor.name;
                    setRenaming({ monitor: menu.monitor, name });
                    setMenu(null);
                },
            },
            {
                label: "Manage websites…",
                onSelect: () => {
                    setLinkServer(menu.monitor);
                    setMenu(null);
                },
            },
        ];

        // The same counts the card prints, from the latest sample the board
        // already holds, so the menu and the warning line agree.
        const monitor = server?.monitor ?? menu.monitor;
        const warnings = agentWarningCounts(server?.metrics.agent, monitor).total;
        if (menu.monitor.type === "push" && warnings > 0) {
            items.push({
                label: `Clear agent warnings (${warnings})`,
                onSelect: () => {
                    setMenu(null);
                    void clearAgentWarnings(menu.monitor.id).catch((failure) => {
                        setError(failure instanceof Error ? failure.message : "Clear failed.");
                    });
                },
            });
        }

        // Mute only a red card; a muted one offers Unmute, which clears every
        // mute covering what is down on it (the server's own and any set on
        // its websites from the dashboard).
        const links = server?.links ?? [];
        const red = monitor.status === 0 || links.some((link) => link.status === 0);
        const mute = cardMute(monitor, links, covered);
        if (red && !mute.muted) {
            items.push({
                label: "Mute",
                onSelect: () => {
                    setMenu(null);
                    void muteMonitor(menu.monitor.id).catch((failure) => {
                        setError(failure instanceof Error ? failure.message : "Mute failed.");
                    });
                },
            });
        } else if (mute.muted) {
            items.push({
                label: "Unmute",
                onSelect: () => {
                    setMenu(null);
                    void (async () => {
                        for (const id of mute.coveredDown) {
                            await unmuteMonitor(id);
                        }
                    })().catch((failure) => {
                        setError(failure instanceof Error ? failure.message : "Unmute failed.");
                    });
                },
            });
        }
        return items;
    }, [menu, servers, covered]);
    // Resolved scope names for the wall header; raw filter when unresolvable.
    const [scopeNames, setScopeNames] = useState<string[]>([]);
    const scopeTitle = scopeNames.length > 0 ? scopeNames.join(", ") : filter;

    // Freshness must age even when the last/only host stops sending.
    useEffect(() => {
        const timer = window.setInterval(() => {
            if (!document.hidden) {
                refreshFreshness(Date.now());
            }
        }, FRESHNESS_TICK_MS);
        return () => window.clearInterval(timer);
    }, []);

    const gridRef = useRef<HTMLDivElement>(null);
    const resumeTimer = useRef<number | undefined>(undefined);

    const params = useMemo(() => new URLSearchParams(window.location.search), []);
    const rotateMs = intParam(params, "rotate", 5, 1, 300) * 1000;
    const rawPerPage = intParam(params, "perPage", 0, 1, 200);
    const overridePerPage = params.has("perPage") && rawPerPage > 0 ? rawPerPage : null;

    // -- data ---------------------------------------------------------------

    useEffect(() => {
        let alive = true;
        let roster = new Map<number, MonitorSummary>();
        // Group scope for this board, recomputed on every snapshot: a group
        // rename takes effect on the next (re)connect, same as ordering.
        let scopeIds: Set<number> | null = null;
        const order = (a: FleetServer, b: FleetServer) =>
            (roster.get(a.monitor.parent ?? -1)?.weight ?? 0) - (roster.get(b.monitor.parent ?? -1)?.weight ?? 0) ||
            (a.monitor.weight ?? 0) - (b.monitor.weight ?? 0) ||
            a.monitor.name.localeCompare(b.monitor.name);

        // Backups are secondary: a failed listing keeps the last known agents
        // and logs once, and never breaks the board.
        let backupsWarned = false;
        const backupsLoader = new AbortController();
        // One listing in flight at a time: upload progress emits a backups
        // event about once a second, and overlapping fetches could also land
        // out of order.
        const loadBackups = serialRefresh(async () => {
            try {
                const agents = await fetchAllBackupAgents(backupsLoader.signal);
                if (alive) {
                    setBackups(groupBackupsByMonitor(agents));
                }
            } catch (e) {
                if (!backupsWarned && !(e instanceof DOMException && e.name === "AbortError")) {
                    backupsWarned = true;
                    console.warn("Superboard: backup agents unavailable", e);
                }
            }
        });

        async function load(signal?: AbortSignal) {
            // Alongside the board load, on every (re)connect snapshot.
            void loadBackups();
            try {
                const monitors = await fetchAllMonitors(signal);
                roster = new Map(monitors.map((m) => [m.id, m]));
                const matched = filter ? matchGroups(monitors, filter) : [];
                scopeIds = filter ? new Set(matched.map((g) => g.id)) : null;

                // Groups are containers, not servers; anything else that has
                // recent metrics is one. Zero configuration, and a server that
                // stops pushing ages out of the board on its own. One bulk
                // request, not one per monitor, so the board sips the rate
                // budget instead of drinking it. A group scope narrows the
                // candidates to that group's children; ungrouped monitors
                // never match a scope.
                const candidates = monitors.filter(
                    (m) =>
                        m.type !== "group" &&
                        m.active !== false &&
                        (!scopeIds || (m.parent != null && scopeIds.has(m.parent)))
                );
                const next = await toFleetServers(candidates, signal);

                // Hosted-website links, fetched in the same batches as metrics:
                // one request per 200 servers, never one per card.
                const linkBatches = Array.from({ length: Math.ceil(next.length / 200) }, (_, index) =>
                    fetchBulkMonitorLinks(
                        next.slice(index * 200, (index + 1) * 200).map((s) => s.monitor.id),
                        signal
                    )
                );
                const linkServers: Record<string, MonitorLinks> = {};
                for (const batch of await Promise.all(linkBatches)) {
                    Object.assign(linkServers, batch.servers);
                }
                for (const server of next) {
                    server.links = linkServers[String(server.monitor.id)]?.resolved ?? [];
                }

                if (!alive) {
                    return;
                }

                setScopeNames(matched.map((g) => g.name));
                setCovered(coveredIds(monitors));
                // Operator-controlled order: parent group weight, then the
                // monitor's own weight, then name. Ties fall back to name so
                // the board never reshuffles between refreshes.
                next.sort(order);

                setServers(next);
                setError(null);
                setLiveLostAt(null);
                if (kiosk) {
                    setRoster(monitors);
                    setScope(scopeIds);
                }
            } catch (e) {
                if (!alive) {
                    return;
                }
                if (e instanceof ApiError && e.status === 401) {
                    onDisconnect();
                    return;
                }
                setError(e instanceof Error ? e.message : "Could not load the board.");
                setLiveLostAt((since) => since ?? Date.now());
                throw e;
            } finally {
                if (alive) {
                    setLoaded(true);
                }
            }
        }

        // Always load once, even if the tab is hidden at mount: a kiosk that
        // wakes up foregrounded must never flash "no servers" because the
        // first fetch was cancelled by a visibility change. The interval,
        // however, skips hidden ticks — no point polling a board nobody sees.
        //
        // Live events are queued and applied in one render per window: a
        // metrics sample arrives every second per server, and re-rendering the
        // wall per event makes the batch the board's hottest path.
        const flush = (events: LiveEvent[]) => {
            if (!alive) {
                return;
            }
            const metricsById = new Map<number, Extract<LiveEvent, { type: "metrics" }>>();
            const patches = new Map<number, Partial<MonitorSummary>>();
            for (const event of events) {
                if (event.type === "heartbeat") {
                    const monitor = roster.get(event.monitorId);
                    if (monitor) {
                        roster.set(event.monitorId, { ...monitor, ...event.patch });
                    }
                    patches.set(event.monitorId, { ...patches.get(event.monitorId), ...event.patch });
                } else if (event.type === "metrics") {
                    const current = roster.get(event.monitorId);
                    if (scopeIds && !(current && current.parent != null && scopeIds.has(current.parent))) {
                        continue;
                    }
                    metricsById.set(event.monitorId, event);
                }
            }
            if (kiosk && patches.size) {
                setRoster((list) =>
                    list.map((monitor) => {
                        const patch = patches.get(monitor.id);
                        return patch ? { ...monitor, ...patch } : monitor;
                    })
                );
            }
            setServers((previous) => {
                // A metrics event for a host the board has never seen adds its
                // card; everything else patches cards in place.
                const present = new Set(previous.map((server) => server.monitor.id));
                const additions: FleetServer[] = [];
                for (const [id, event] of metricsById) {
                    const monitor = roster.get(id);
                    if (!present.has(id) && monitor?.active && monitor.type !== "group") {
                        additions.push({
                            monitor,
                            time: event.time,
                            metrics: event.metrics,
                            cpuPeak10m: event.cpuPeak10m,
                            links: [],
                        });
                    }
                }
                const base = additions.length ? [...previous, ...additions] : previous;
                let changed = additions.length > 0;
                const updated = base.map((server) => {
                    let next = server;
                    const metrics = metricsById.get(server.monitor.id);
                    if (metrics) {
                        next = {
                            ...next,
                            time: metrics.time,
                            metrics: metrics.metrics,
                            cpuPeak10m: metrics.cpuPeak10m,
                        };
                    }
                    const own = patches.get(server.monitor.id);
                    if (own) {
                        next = { ...next, monitor: { ...next.monitor, ...own } };
                    }
                    // A linked website's heartbeat updates its chip on every
                    // server that hosts it, without refetching the links.
                    if (next.links?.length) {
                        let linksChanged = false;
                        const links = next.links.map((link) => {
                            const patch = patches.get(link.id);
                            if (!patch) {
                                return link;
                            }
                            linksChanged = true;
                            return {
                                ...link,
                                status: patch.status ?? link.status,
                                ping: patch.ping ?? link.ping,
                                lastCheck: patch.lastCheck ?? link.lastCheck,
                            };
                        });
                        if (linksChanged) {
                            next = { ...next, links };
                        }
                    }
                    if (next !== server) {
                        changed = true;
                    }
                    return next;
                });
                if (!changed) {
                    return previous;
                }
                return additions.length ? updated.sort(order) : updated;
            });
            setError(null);
            setLiveLostAt(null);
        };

        const batcher = new EventBatcher<LiveEvent>(SUPERBOARD_BATCH_MS, flush);
        const onVisibility = () => {
            if (document.hidden) {
                batcher.pause();
            } else {
                batcher.resume();
            }
        };
        document.addEventListener("visibilitychange", onVisibility);
        if (document.hidden) {
            batcher.pause();
        }

        const stop = subscribeLive({
            snapshot: load,
            backups: () => void loadBackups(),
            event: (event) => batcher.push(event),
            error: (error) => {
                if (!alive) {
                    return;
                }
                if (error instanceof ApiError && (error.status === 401 || error.status === 403)) {
                    onDisconnect();
                    return;
                }
                setError("Live updates disconnected; reconnecting. Last readings remain visible.");
                setLiveLostAt((since) => since ?? Date.now());
                // A metrics-free/new host is discovered on reconnect snapshot.
            },
        });
        return () => {
            alive = false;
            document.removeEventListener("visibilitychange", onVisibility);
            batcher.dispose();
            backupsLoader.abort();
            stop();
        };
    }, [onDisconnect, filter, kiosk]);

    // Pause work while the tab is hidden; resume when it comes back.
    useEffect(() => {
        const onVisibility = () => setVisible(!document.hidden);
        document.addEventListener("visibilitychange", onVisibility);
        return () => document.removeEventListener("visibilitychange", onVisibility);
    }, []);

    // -- how many cards fit -------------------------------------------------

    useEffect(() => {
        const el = gridRef.current;
        if (!el) {
            return;
        }

        // Measure from the observer's entry: `getBoundingClientRect()` on every
        // card forced a layout pass each time the grid resized.
        const measure = (entry?: ResizeObserverEntry) => {
            const width = entry?.contentRect.width ?? el.clientWidth;
            const height = entry?.contentRect.height ?? el.clientHeight;
            const cols = Math.max(1, Math.floor((width + GAP) / (MIN_CARD_W + GAP)));
            const rows = Math.max(1, Math.floor((height + GAP) / (MIN_CARD_H + GAP)));
            setLayout((prev) => (prev.cols === cols && prev.rows === rows ? prev : { cols, rows }));
        };

        measure();
        const observer = new ResizeObserver((entries) => {
            const entry = entries.find((candidate) => candidate.target === el);
            if (entry) {
                measure(entry);
            }
        });
        observer.observe(el);
        return () => observer.disconnect();
        // Re-observed when the page changes: a different page holds cards of a
        // different height, and the grid itself may not resize.
    }, [servers.length, page]);

    // A tall GPU card must not force eight hosts onto rotating single rows.
    // Pack at least ten per page; CSS uses additional rows/scrolling as needed.
    const perPage = fleetPageSize(layout.cols, layout.rows, overridePerPage);
    const pageCount = Math.max(1, Math.ceil(servers.length / perPage));
    const pageServers = servers.slice(page * perPage, page * perPage + perPage);

    // Keep the page in range as the fleet or the viewport changes.
    useEffect(() => {
        if (page >= pageCount) {
            setPage(0);
        }
    }, [page, pageCount]);

    // -- rotation -----------------------------------------------------------

    useEffect(() => {
        if (
            kiosk ||
            paused ||
            !visible ||
            pageCount <= 1 ||
            historyId !== null ||
            menu !== null ||
            renaming !== null ||
            linkServer !== null
        ) {
            return;
        }
        const timer = window.setInterval(() => setPage((p) => (p + 1) % pageCount), rotateMs);
        return () => window.clearInterval(timer);
    }, [kiosk, paused, visible, pageCount, rotateMs, historyId, menu, renaming, linkServer]);

    /** Any interaction pauses rotation for a while, so investigation is possible. */
    function noteInteraction() {
        setPaused(true);
        window.clearTimeout(resumeTimer.current);
        resumeTimer.current = window.setTimeout(() => setPaused(false), IDLE_RESUME_MS);
    }

    useEffect(() => () => window.clearTimeout(resumeTimer.current), []);

    // Muted outages leave "down" and are counted on their own.
    const down = servers.filter((s) => s.monitor.status === 0 && !covered.has(s.monitor.id)).length;
    const mutedCount = servers.filter((s) => cardMute(s.monitor, s.links ?? [], covered).muted).length;
    const rotated = pageCount > 1;

    const position = (
        <span className="tnum text-meta text-muted">
            {page + 1} / {pageCount}
            {paused && rotated ? <span className="ml-2 font-semibold text-status-warn">paused</span> : null}
        </span>
    );

    // -- render -------------------------------------------------------------

    // The wall is display-only: its own layout, no menus, dialogs or pause.
    if (kiosk && !(loaded && servers.length === 0)) {
        return (
            <KioskBoard
                servers={servers}
                backups={backups}
                covered={covered}
                roster={roster}
                scopeIds={scope}
                scopeTitle={filter ? scopeTitle : null}
                now={now}
                loaded={loaded}
                liveLostAt={liveLostAt}
                rotateMs={rotateMs}
            />
        );
    }

    const content =
        loaded && servers.length === 0 ? (
            <EmptyState
                className="h-full"
                icon={<Monitor />}
                title={filter ? `No servers in scope “${scopeTitle}”` : "No servers reporting yet"}
                description={
                    filter
                        ? "Check the group name in the URL, or link these monitors to a group in the admin panel."
                        : "Install the Superboard agent on a box, or POST metrics to a push monitor. Any monitor that sends a metrics sample shows up here automatically."
                }
            />
        ) : (
            <div
                ref={gridRef}
                className="fleet-grid grid min-h-0 flex-1 items-start content-start gap-2 overflow-y-auto"
                style={{
                    gridTemplateColumns: `repeat(${layout.cols}, minmax(0, 1fr))`,
                }}
            >
                {pageServers.map((server) => (
                    <FleetCard
                        key={server.monitor.id}
                        server={server}
                        backups={backups.get(server.monitor.id)}
                        covered={covered}
                        stale={isSampleStale(server.metrics, server.time, server.monitor.interval || 60, now)}
                        peakFresh={isPeakFresh(server.cpuPeak10m?.at, now)}
                        onOpenHistory={openHistory}
                        onMenu={openMenu}
                    />
                ))}
            </div>
        );

    const body = (
        <div
            className="superboard flex h-full min-h-0 flex-col"
            data-kiosk={kiosk || undefined}
            onPointerDown={noteInteraction}
            onKeyDown={noteInteraction}
            onTouchStart={noteInteraction}
        >
            {kiosk ? (
                <div className="flex items-center px-4 py-2">
                    <span className="text-heading font-semibold tracking-[-0.01em]">
                        KoreMonitor <span className="font-normal text-muted">Superboard</span>
                        {filter ? <span className="font-normal text-muted"> · {scopeTitle}</span> : null}
                    </span>
                </div>
            ) : (
                <div className="flex items-center gap-3 border-b border-border px-4 py-2">
                    <Button asChild variant="ghost" size="sm" className="font-semibold">
                        <a href="/monitors">
                            <ArrowLeft />
                            KoreMonitor
                        </a>
                    </Button>
                    <span className="text-sub text-muted">Superboard</span>
                    {filter ? <span className="text-meta text-muted">· {scopeTitle}</span> : null}
                    <span className="text-meta text-muted">
                        <span className="tnum">{servers.length}</span> {servers.length === 1 ? "server" : "servers"}
                        {down > 0 ? <span className="ml-1 font-semibold text-status-down">· {down} down</span> : null}
                        {mutedCount > 0 ? (
                            <span className="ml-1 text-status-down-muted">· {mutedCount} muted</span>
                        ) : null}
                    </span>
                    <div className="ml-auto flex items-center gap-3">
                        {position}
                        <Button asChild size="sm">
                            <a href={filter ? `/superboard/kiosk/${encodeScope(filter)}` : "/superboard/kiosk"}>
                                Kiosk
                            </a>
                        </Button>
                        <Button size="sm" variant="ghost" onClick={() => void signOut()}>
                            Sign out
                        </Button>
                    </div>
                </div>
            )}

            {error ? (
                <Alert banner tone="danger">
                    {error}
                </Alert>
            ) : null}

            <div className={`flex min-h-0 flex-1 flex-col p-4 ${kiosk ? "pt-0" : ""}`}>{content}</div>
            <Dialog open={historyMonitor !== undefined} onOpenChange={(open) => !open && closeHistory()}>
                {/* Wider than kore-ui's lg (680px): two charts side by side. */}
                <DialogContent
                    className="w-[min(1040px,calc(100vw-32px))]"
                    title={`Load history: “${historyMonitor?.name ?? "Server"}”`}
                    description="CPU, RAM, GPU and VRAM over the chosen range."
                >
                    <DialogBody>{historyMonitor ? <LoadHistory monitorId={historyMonitor.id} /> : null}</DialogBody>
                </DialogContent>
            </Dialog>
            {menu ? <ServerMenu anchor={menu} items={menuItems} onClose={() => setMenu(null)} /> : null}
            {renaming ? (
                <RenameDialog
                    monitor={renaming.monitor}
                    currentName={renaming.name}
                    onClose={() => setRenaming(null)}
                />
            ) : null}
            {linkServer ? <WebsiteLinkDialog server={linkServer} onClose={() => setLinkServer(null)} /> : null}
        </div>
    );

    // Kiosk fills the viewport and does not scroll: the wall URL is opened
    // fullscreen and must never show a scrollbar.
    return kiosk ? (
        <div className="h-screen w-screen overflow-hidden">{body}</div>
    ) : (
        <div className="h-screen">{body}</div>
    );
}

/**
 * Encode a raw group scope back into a URL segment, keeping commas as the
 * multi-group delimiter.
 */
function encodeScope(filter: string): string {
    return filter
        .split(",")
        .map((part) => encodeURIComponent(part.trim()))
        .join(",");
}

/** Sign this browser out and go to the sign-in page. */
async function signOut(): Promise<void> {
    try {
        await api("/api/v1/auth/session", { method: "DELETE" });
    } finally {
        window.location.assign("/sign-in");
    }
}

/**
 * Superboard entry point. The session cookie authenticates the board like
 * every admin page. When the session is refused (signed out elsewhere, a
 * revoked screen token), the desk board goes to sign-in and the kiosk shows
 * the Kore ID sign-in in place, so a wall screen never lands on a password form.
 * @param props.kiosk Render chrome-free for a wall display
 * @param props.filter Group scope from the URL, or null for the whole fleet
 * @param props.signedOut The server found no session (kiosk only)
 */
export function SuperboardApp({
    kiosk,
    filter,
    signedOut = false,
}: {
    kiosk: boolean;
    filter: string | null;
    signedOut?: boolean;
}) {
    const [refused, setRefused] = useState(signedOut);
    const onUnauthorized = useCallback(() => {
        if (kiosk) {
            setRefused(true);
            return;
        }
        const here = window.location.pathname + window.location.search;
        window.location.assign(`/sign-in?expired=1&next=${encodeURIComponent(here)}`);
    }, [kiosk]);

    if (refused) {
        return <KioskSignIn />;
    }
    return <Superboard kiosk={kiosk} filter={filter} onDisconnect={onUnauthorized} />;
}
