import type { Metadata } from "next";
import { notFound } from "next/navigation";

import { BackupAgentDetail } from "@/components/backups/backup-agent-detail";
import { PageHeader } from "@qarasky/kore-ui";
import { fetchBackupRuns } from "@/lib/backups-api";
import { fetchAllBackupAgents } from "@/lib/monitors-api";

export const metadata: Metadata = { title: "Backup agent · KoreMonitor" };

/** One backup agent. The API has no single-agent read, so the page finds it in the full list. */
export default async function BackupAgentPage({ params }: { params: Promise<{ id: string }> }) {
    const { id } = await params;
    // The list says whether the agent exists; its runs do not depend on that
    // answer, so both start together instead of the runs waiting for the list.
    const agentsPromise = fetchAllBackupAgents();
    const runsPromise = fetchBackupRuns(id).then(
        (answer) => ({ ok: true as const, runs: answer.runs }),
        (error: unknown) => ({ ok: false as const, error })
    );
    const agent = (await agentsPromise).find((candidate) => candidate.id === id);
    if (!agent) {
        // Settle the runs read so a rejected promise is never left unhandled.
        await runsPromise;
        notFound();
    }
    const runs = await runsPromise;
    if (!runs.ok) {
        throw runs.error;
    }
    return (
        <>
            <PageHeader breadcrumbs={[{ label: "Backups", href: "/backups" }]} title={agent.name} />
            <BackupAgentDetail initialAgent={agent} initialRuns={runs.runs} />
        </>
    );
}
