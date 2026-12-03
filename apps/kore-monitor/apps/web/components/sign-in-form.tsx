"use client";

import { useEffect, useState } from "react";

import { AuthScreen } from "@qarasky/kore-ui";

import { api } from "@/lib/api";
import { NO_SIGN_IN, type SignInMethods, ssoErrorMessage, ssoStartHref, toMethods } from "@/lib/sso";

/**
 * Kore ID is the only way in. With it configured the screen offers
 * "Continue with Kore ID"; without it, it says no sign-in method is set up.
 * The page reads the methods on the server, so `initial` is normally set and
 * only a page rendered without it falls back to fetching here.
 */
export function SignInForm({
    next,
    expired,
    ssoError,
    initial = null,
    unreachable: initialUnreachable = false,
}: {
    next: string | null;
    expired: boolean;
    ssoError: string | null;
    /** What the server read; null asks this component to fetch. */
    initial?: SignInMethods | null;
    /** The server could not reach the API. */
    unreachable?: boolean;
}) {
    // Which methods this instance allows; null until the backend has said.
    const [methods, setMethods] = useState<SignInMethods | null>(initial);
    const [unreachable, setUnreachable] = useState(initialUnreachable);

    useEffect(() => {
        if (initial !== null) {
            return;
        }
        api<Record<string, unknown>>("/api/v1/auth/sso/config")
            .then((answer) => setMethods(toMethods(answer)))
            .catch(() => {
                setMethods(NO_SIGN_IN);
                setUnreachable(true);
            });
    }, [initial]);

    const shared = { app: "flatline" as const };

    if (methods === null) {
        return <AuthScreen {...shared} description="Signing in…" />;
    }

    const notice = expired ? "Your session ended. Sign in again." : undefined;
    const sso = methods.sso ? { href: ssoStartHref(next) } : undefined;
    const error = unreachable
        ? "Could not reach KoreMonitor. Try again."
        : !methods.sso
          ? "No sign-in method is configured on this instance. Ask an administrator to set KORE_ID_ISSUER."
          : ssoErrorMessage(ssoError);

    return (
        <AuthScreen
            {...shared}
            description={methods.sso ? "Sign in to monitor your sites and servers." : undefined}
            sso={sso}
            error={error}
            notice={notice}
        />
    );
}
