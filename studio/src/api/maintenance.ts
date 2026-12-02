// The maintenance fence as every signed-in user reads it — the studio banner's
// source. Admin reads and writes of the full record live in adminSettings.ts.
import type { components } from "./schema";
import { apiGet } from "./typed";

export type MaintenanceNotice = components["schemas"]["maintenanceNotice"];

export const maintenanceNoticeQueryKey = ["maintenance-notice"] as const;

// getMaintenanceNotice reads GET /api/me/maintenance: whether new launches
// are refused and, while they are, since when and the operator's reason. The
// typed client checks the path against the generated route table.
export function getMaintenanceNotice(): Promise<MaintenanceNotice> {
  return apiGet("/api/me/maintenance");
}
