// Run policy console (super-admin, cloud): the platform level of the run
// policy cascade (ADR-183) — the default every org, team and bot inherits
// unless it sets its own. The gates are the settings consoles' (super-admin,
// cloud mode, the console nav); the editor is the one every level shares.

import { useAuth } from "@/auth/AuthContext";
import { CloudOnlyNotice } from "@/components/shared/CloudOnlyNotice";
import RunPolicySection from "@/components/shared/RunPolicySection";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { useServerInfoStore } from "@/store/serverInfo";

import AdminNav from "../AdminNav";

export default function RunPolicyPage() {
  const { user } = useAuth();
  const isSuper = user?.is_super_admin ?? false;
  const serverInfo = useServerInfoStore((s) => s.info);
  const isCloud = serverInfo?.mode === "cloud";
  useHeaderSlot({ left: <span className="text-sm font-semibold">Run policy</span>, right: null });

  if (!isSuper) {
    return (
      <div className="p-6">
        <p className="text-sm text-fg-muted">Super-admin only.</p>
      </div>
    );
  }
  if (serverInfo && !isCloud) {
    return (
      <div className="h-full overflow-auto">
        <div className="max-w-3xl mx-auto p-3 sm:p-6">
          <CloudOnlyNotice feature="Run policy" />
        </div>
      </div>
    );
  }
  return (
    <div className="h-full overflow-auto">
      <div className="max-w-3xl mx-auto p-3 sm:p-6 space-y-4">
        <AdminNav />
        <p className="text-caption text-fg-subtle max-w-2xl">
          The platform level: what every organization, team and bot inherits unless it sets its own.
        </p>
        <RunPolicySection level={{ scope: "platform" }} canManage />
      </div>
    </div>
  );
}
