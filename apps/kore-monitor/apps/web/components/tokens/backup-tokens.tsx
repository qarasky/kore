"use client";

import {
    Badge,
    EmptyState,
    SectionHeader,
    Table,
    TableBody,
    TableCell,
    TableEmpty,
    TableHead,
    TableHeader,
    TableRow,
    TableRowHeader,
} from "@qarasky/kore-ui";
import { DatabaseBackup } from "lucide-react";
import Link from "next/link";
import { useMemo } from "react";

import { useBoardData } from "@/components/board/board-data";

/**
 * Every backup agent's token state. Tokens are rotated and revoked on the
 * agent's own page, where the new value is shown once; this list says which
 * agents hold a live token and links there.
 *
 * The agents come from the board's one listing (loaded with the roster,
 * refreshed on `backups` events) instead of a fresh read every time this tab
 * is opened.
 */
export function BackupTokens() {
    const { monitors, backups, ready } = useBoardData();
    const names = useMemo(() => new Map(monitors.map((m) => [m.id, m.name])), [monitors]);
    const agents = useMemo(() => [...backups].sort((a, b) => a.name.localeCompare(b.name)), [backups]);

    return (
        <section aria-labelledby="backup-tokens" className="flex flex-col">
            <SectionHeader
                title={<span id="backup-tokens">Backup agent tokens</span>}
                description="One per backup agent. Rotate or revoke a token on the agent's page under Backups."
            />
            {ready && agents.length === 0 ? (
                <EmptyState
                    icon={<DatabaseBackup />}
                    title="No backup agents yet"
                    description="Add one under Backups. Its token is shown once when you make it."
                />
            ) : (
                <Table caption="Backup agent tokens">
                    <TableHeader>
                        <TableRow>
                            <TableHead>Backup agent</TableHead>
                            <TableHead>Token</TableHead>
                            <TableHead className="max-sm:hidden">Server</TableHead>
                        </TableRow>
                    </TableHeader>
                    <TableBody>
                        {!ready ? (
                            <TableEmpty colSpan={3}>Loading…</TableEmpty>
                        ) : (
                            agents.map((agent) => (
                                <TableRow key={agent.id}>
                                    <TableRowHeader>
                                        <Link
                                            href={`/backups/${encodeURIComponent(agent.id)}`}
                                            className="block max-w-72 truncate font-medium hover:underline"
                                        >
                                            {agent.name}
                                        </Link>
                                    </TableRowHeader>
                                    <TableCell>
                                        {agent.credentialActive ? (
                                            <Badge tone="success">Active</Badge>
                                        ) : (
                                            <Badge tone="warning">Revoked</Badge>
                                        )}
                                    </TableCell>
                                    <TableCell muted className="max-sm:hidden">
                                        {agent.monitorId === null ? "—" : (names.get(agent.monitorId) ?? "—")}
                                    </TableCell>
                                </TableRow>
                            ))
                        )}
                    </TableBody>
                </Table>
            )}
        </section>
    );
}
