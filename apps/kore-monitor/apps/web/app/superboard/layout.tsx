import { OverlaysProvider } from "@/components/overlays-provider";

/**
 * The wall board has its own full-screen layout (no app shell): kore-ui
 * tokens and parts, with the fleet card grid in globals.css ("Superboard").
 * It carries the tooltip and toast hosts its cards use.
 */
export default function SuperboardLayout({ children }: { children: React.ReactNode }) {
    return (
        <div className="min-h-svh bg-bg text-text">
            <OverlaysProvider>{children}</OverlaysProvider>
        </div>
    );
}
