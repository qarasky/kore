"use client";

import { ToastProvider, TooltipProvider } from "@qarasky/kore-ui";

/**
 * The Radix hosts the operator UI needs: shared tooltip delays and the toast
 * region.
 *
 * Mounted by the admin shell and the Superboard, not at the root: the public
 * status pages and the sign-in screen use neither, and shipping Radix's
 * tooltip and toast code to them was ~60 KB of unused JavaScript.
 * (`Tooltip` and `IconButton` carry their own tiny provider, so a stray
 * tooltip still works without this.)
 */
export function OverlaysProvider({ children }: { children: React.ReactNode }) {
    return (
        <TooltipProvider>
            <ToastProvider>{children}</ToastProvider>
        </TooltipProvider>
    );
}
