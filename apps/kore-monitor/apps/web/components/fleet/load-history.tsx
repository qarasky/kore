"use client";

import { memo, useEffect, useMemo, useState } from "react";

import { InlineMessage, ToggleGroup, ToggleGroupItem } from "@qarasky/kore-ui";
import { historyPath, historyRefreshMs, historyTimeoutMs } from "@/lib/history-chart";
import type { HistoryMetric, MetricsHistorySummary } from "@/lib/monitor-types";
import { fetchMetricsHistory } from "@/lib/monitors-api";
import { percentage } from "@/lib/fleet-presentation";

const RANGES = [
    { label: "10m", hours: 1 / 6 },
    { label: "1h", hours: 1 },
    { label: "6h", hours: 6 },
    { label: "24h", hours: 24 },
    { label: "7d", hours: 168 },
    { label: "30d", hours: 720 },
    { label: "1y", hours: 8760 },
];
const CHARTS: { key: HistoryMetric; label: string; color: string }[] = [
    { key: "cpu", label: "Total CPU", color: "var(--color-chart-1)" },
    { key: "ram", label: "RAM", color: "var(--color-chart-2)" },
    { key: "gpu", label: "GPU · first device", color: "var(--color-chart-3)" },
    { key: "vram", label: "VRAM · first device", color: "var(--color-chart-4)" },
];

/** Formatters built once: a chart hover used to build one per pointer move. */
const AXIS_FORMAT = new Intl.DateTimeFormat(undefined, {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
});
const FULL_FORMAT = new Intl.DateTimeFormat(undefined);

/** Index of the sample nearest `time` that has a value for `metric`, or -1. */
function closestWithValue(times: number[], values: (number | null)[], time: number): number {
    if (times.length === 0) {
        return -1;
    }
    // First index whose timestamp is at or after `time`.
    let lo = 0;
    let hi = times.length - 1;
    while (lo < hi) {
        const mid = (lo + hi) >> 1;
        if (times[mid] < time) {
            lo = mid + 1;
        } else {
            hi = mid;
        }
    }
    // Walk outwards from there, nearest timestamp first, until a value turns up.
    let left = lo;
    let right = lo;
    for (let guard = 0; guard <= times.length; guard++) {
        const dl = left >= 0 ? Math.abs(times[left] - time) : Infinity;
        const dr = right < times.length ? Math.abs(times[right] - time) : Infinity;
        if (!Number.isFinite(dl) && !Number.isFinite(dr)) {
            return -1;
        }
        const index = dl <= dr ? left : right;
        if (values[index] !== null) {
            return index;
        }
        if (index === left) {
            left--;
        } else {
            right++;
        }
    }
    return -1;
}

function HistoryChart({
    data,
    metric,
    label,
    color,
}: {
    data: MetricsHistorySummary;
    metric: HistoryMetric;
    label: string;
    color: string;
}) {
    const [hover, setHover] = useState<number | null>(null);
    const stats = data.stats[metric];
    const path = useMemo(
        () => historyPath(data.series, metric, data.from, data.to, data.bucketSeconds),
        [data, metric]
    );
    // Parsing every timestamp once per data change, not on every pointer move.
    const geometry = useMemo(() => {
        const from = Date.parse(data.from);
        const to = Date.parse(data.to);
        const times = data.series.map((sample) => Date.parse(sample.time));
        const values = data.series.map((sample) => sample[metric]);
        const only = values.findIndex((value) => value !== null);
        const count = values.reduce<number>((sum, value) => sum + (value === null ? 0 : 1), 0);
        return { from, to, times, values, only: count === 1 ? only : -1 };
    }, [data, metric]);
    const point = hover === null ? null : data.series[hover];
    return (
        <section className="history-chart" style={{ "--history-line": color } as React.CSSProperties}>
            <header className="flex items-baseline justify-between gap-3">
                <h3>{label}</h3>
                <span className="tnum text-meta text-muted">
                    {stats ? `${stats.count.toLocaleString()} samples` : "No readings"}
                </span>
            </header>
            {stats ? (
                <>
                    <dl className="history-stats tnum">
                        {(
                            [
                                ["Mean", stats.mean],
                                ["Peak", stats.max],
                                ["p90", stats.p90],
                                ["p95", stats.p95],
                                ["p99", stats.p99],
                            ] as const
                        ).map(([name, value]) => (
                            <div
                                key={name}
                                title={
                                    name.startsWith("p")
                                        ? `${name.slice(1)}% of archived readings are at or below this load`
                                        : undefined
                                }
                            >
                                <dt>{name}</dt>
                                <dd>{percentage(value)}</dd>
                            </div>
                        ))}
                    </dl>
                    <svg
                        viewBox="0 0 600 160"
                        role="img"
                        aria-label={`${label} history: mean ${percentage(stats.mean)}, p95 ${percentage(stats.p95)}, peak ${percentage(stats.max)}`}
                        onPointerLeave={() => setHover(null)}
                        onPointerMove={(event) => {
                            const rect = event.currentTarget.getBoundingClientRect();
                            const fraction = Math.max(
                                0,
                                Math.min(1, (((event.clientX - rect.left) / rect.width) * 600 - 28) / 544)
                            );
                            const { from, to, times, values } = geometry;
                            const time = from + fraction * (to - from);
                            const best = closestWithValue(times, values, time);
                            setHover(best < 0 ? null : best);
                        }}
                    >
                        {[0, 25, 50, 75, 100].map((value) => (
                            <g key={value}>
                                <line
                                    x1="28"
                                    x2="572"
                                    y1={142 - value * 1.26}
                                    y2={142 - value * 1.26}
                                    stroke="var(--color-border)"
                                />
                                <text x="2" y={146 - value * 1.26} fill="var(--color-muted)" fontSize="10">
                                    {value}
                                </text>
                            </g>
                        ))}
                        <path d={path} fill="none" stroke={color} strokeWidth="2" vectorEffect="non-scaling-stroke" />
                        {geometry.only >= 0 ? (
                            <circle
                                cx={
                                    28 +
                                    ((geometry.times[geometry.only] - geometry.from) / (geometry.to - geometry.from)) *
                                        544
                                }
                                cy={142 - stats.mean * 1.26}
                                r="3"
                                fill={color}
                            />
                        ) : null}
                        {point && point[metric] !== null && hover !== null ? (
                            <circle
                                cx={
                                    28 + ((geometry.times[hover] - geometry.from) / (geometry.to - geometry.from)) * 544
                                }
                                cy={142 - point[metric] * 1.26}
                                r="4"
                                fill={color}
                            />
                        ) : null}
                    </svg>
                    <div className="history-axis">
                        <span>{AXIS_FORMAT.format(geometry.from)}</span>
                        <span>{AXIS_FORMAT.format(geometry.to)}</span>
                    </div>
                    <p className="history-hover tnum">
                        {point && hover !== null
                            ? `${FULL_FORMAT.format(geometry.times[hover])} · ${percentage(point[metric] ?? undefined)} bucket average`
                            : "Hover to inspect a reading"}
                    </p>
                </>
            ) : (
                <p className="history-no-data">No {label.toLowerCase()} samples in this range.</p>
            )}
        </section>
    );
}

/**
 * A server's load history: range buttons, then CPU, RAM, GPU and VRAM
 * charts with mean, peak and percentiles. Refreshes on the range's own
 * cadence while the tab is visible; a request that hangs past its deadline
 * is abandoned and retried on the next refresh.
 */
export const LoadHistory = memo(function LoadHistory({ monitorId }: { monitorId: number }) {
    const [hours, setHours] = useState(1);
    const [data, setData] = useState<MetricsHistorySummary | null>(null);
    const [error, setError] = useState<string | null>(null);
    const [loading, setLoading] = useState(true);

    useEffect(() => {
        let alive = true,
            busy = false;
        // Aborts whatever is in flight when the range changes or the dialog
        // closes; each request also gets its own deadline below.
        const controller = new AbortController();
        setData(null);
        setLoading(true);
        setError(null);
        async function load() {
            if (busy) {
                return;
            }
            busy = true;
            const request = new AbortController();
            const abort = () => request.abort();
            controller.signal.addEventListener("abort", abort, { once: true });
            const deadline = window.setTimeout(abort, historyTimeoutMs(hours));
            try {
                const result = await fetchMetricsHistory(monitorId, hours, request.signal);
                if (alive) {
                    setData(result);
                    setError(null);
                }
            } catch (e) {
                if (alive) {
                    setError(
                        request.signal.aborted
                            ? "History request timed out; retrying on the next refresh."
                            : e instanceof Error
                              ? e.message
                              : "Could not load history"
                    );
                }
            } finally {
                window.clearTimeout(deadline);
                controller.signal.removeEventListener("abort", abort);
                busy = false;
                if (alive) {
                    setLoading(false);
                }
            }
        }
        void load();
        const timer = window.setInterval(() => {
            if (!document.hidden) {
                void load();
            }
        }, historyRefreshMs(hours));
        return () => {
            alive = false;
            controller.abort();
            window.clearInterval(timer);
        };
    }, [monitorId, hours]);

    return (
        <section aria-label="Load history" className="history-panel">
            <div className="history-controls">
                <ToggleGroup
                    type="single"
                    joined
                    aria-label="History time range"
                    value={String(hours)}
                    onValueChange={(value) => {
                        const range = RANGES.find((item) => String(item.hours) === value);
                        if (range) {
                            setHours(range.hours);
                        }
                    }}
                >
                    {RANGES.map((range) => (
                        <ToggleGroupItem key={range.label} value={String(range.hours)}>
                            {range.label}
                        </ToggleGroupItem>
                    ))}
                </ToggleGroup>
                <span className="text-meta text-muted">Refreshes every 30s</span>
            </div>
            <p className="history-note">
                {data ? `${data.basis}. ` : "Percentiles use archived snapshots (normally every 30s). "}p95 means 95% of
                readings were at or below that load. Charts show bucket averages; gaps are not zeroes.
            </p>
            {error ? <InlineMessage tone="warning">{error}</InlineMessage> : null}
            {loading ? (
                <p className="history-no-data" role="status">
                    Loading history…
                </p>
            ) : data?.samples === 0 ? (
                <p className="history-no-data">
                    No archived readings yet in this range. New agents archive their first sample immediately.
                </p>
            ) : data ? (
                <>
                    {data.capped ? (
                        <InlineMessage tone="warning">
                            Window exceeds the safety limit. These statistics cover only the newest 50,000 samples.
                        </InlineMessage>
                    ) : null}
                    <p className="history-note tnum">
                        {data.samples.toLocaleString()} archived snapshots · {Math.round(data.bucketSeconds)}s chart
                        buckets · available from {data.firstSample ? new Date(data.firstSample).toLocaleString() : "—"}
                    </p>
                    <div className="history-charts">
                        {CHARTS.map((chart) => (
                            <HistoryChart
                                key={chart.key}
                                data={data}
                                metric={chart.key}
                                label={chart.label}
                                color={chart.color}
                            />
                        ))}
                    </div>
                </>
            ) : null}
        </section>
    );
});
