import "server-only";

import { cache } from "react";

import type { MonitorSummary } from "@/lib/monitor-types";
import { fetchAllMonitors } from "@/lib/monitors-api";

/**
 * The whole roster for one server render.
 *
 * The admin layout seeds the board with it and pages that need group names or
 * breadcrumbs read it too; `cache()` answers them all from one request's
 * worth of pages instead of walking the paginated API again per caller.
 */
export const getServerMonitors = cache(async (): Promise<MonitorSummary[]> => fetchAllMonitors());
