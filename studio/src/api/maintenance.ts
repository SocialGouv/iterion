// The maintenance fence as every signed-in user reads it — the studio banner's
// source. Admin reads and writes of the full record live in adminSettings.ts.
import { request } from "./client";
import type { components } from "./schema";

export type MaintenanceNotice = components["schemas"]["maintenanceNotice"];

export const maintenanceNoticeQueryKey = ["maintenance-notice"] as const;

// getMaintenanceNotice reads GET /api/server/maintenance: whether new launches
// are refused and, while they are, since when and the operator's reason.
export function getMaintenanceNotice(): Promise<MaintenanceNotice> {
  return request<MaintenanceNotice>("/server/maintenance");
}
