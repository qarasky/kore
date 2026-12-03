import type { Metadata } from "next";
import { unstable_rethrow } from "next/navigation";

import { SignInForm } from "@/components/sign-in-form";
import { api } from "@/lib/api";
import { NO_SIGN_IN, type SignInMethods, toMethods } from "@/lib/sso";

export const metadata: Metadata = { title: "Sign in · KoreMonitor" };

export default async function SignInPage({
    searchParams,
}: {
    searchParams: Promise<{
        next?: string | string[];
        expired?: string | string[];
        sso_error?: string | string[];
    }>;
}) {
    const params = await searchParams;
    const next = typeof params.next === "string" ? params.next : null;
    const ssoError = typeof params.sso_error === "string" ? params.sso_error : null;
    // Read the sign-in methods on the server: the button is part of the first
    // paint instead of appearing after a round trip. The endpoint is public.
    let methods: SignInMethods = NO_SIGN_IN;
    let unreachable = false;
    try {
        methods = toMethods(await api<Record<string, unknown>>("/api/v1/auth/sso/config"));
    } catch (error) {
        unstable_rethrow(error);
        unreachable = true;
    }
    return (
        <SignInForm
            next={next}
            expired={params.expired !== undefined}
            ssoError={ssoError}
            initial={methods}
            unreachable={unreachable}
        />
    );
}
