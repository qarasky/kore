import "server-only";

import { cache } from "react";

import { api } from "@/lib/api";
import { type Me, toMe } from "@/lib/me";

/**
 * Who is signed in, checked against the API (the proxy only saw a cookie).
 *
 * Memoised per request: the admin layout checks the session and so do pages
 * and helpers that must know the account, and every call was a round trip to
 * the backend with the same answer.
 */
export const currentMe = cache(async (): Promise<Me> => toMe(await api<Record<string, unknown>>("/api/v1/auth/me")));

/**
 * Check the session for real. A session the API rejects sends the person to
 * sign in again (`api()` does that for every server-side call).
 */
export async function requireOperator(): Promise<Me> {
    return currentMe();
}
