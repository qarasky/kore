"use client";

import { LinkProvider, ThemeProvider } from "@qarasky/kore-ui";
import Link from "next/link";

/**
 * The light, page-wide setup: kore-ui's theme and Next's Link.
 *
 * Tooltips and toasts are mounted only where they are used (the admin shell
 * and the Superboard, see `components/overlays-provider.tsx`): public status
 * pages and the sign-in screen do not use them and must not download them.
 */
export function Providers({ children }: { children: React.ReactNode }) {
    return (
        <ThemeProvider>
            <LinkProvider component={Link}>{children}</LinkProvider>
        </ThemeProvider>
    );
}
