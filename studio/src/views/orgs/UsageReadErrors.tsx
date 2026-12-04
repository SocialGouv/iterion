// UsageReadErrors names the reads an org usage view could not make: the
// figures they feed are partial, not zero, and the reader must know which.
// A team's own failed reads are listed from its row, so a caller shown only
// some teams hears of those teams alone.
import type { OrgUsage } from "@/api/usage";
import { InlineBanner } from "@/components/ui/InlineBanner";

export function UsageReadErrors({ usage }: { usage: OrgUsage | null }) {
  const errs = [
    ...(usage?.teams_error ? [usage.teams_error] : []),
    ...(usage?.read_errors ?? []),
    ...(usage?.team_usage ?? []).flatMap((u) =>
      (u.count_errors ?? []).map((e) => `${u.name || u.team_id}: ${e}`),
    ),
  ];
  if (errs.length === 0) return null;
  return (
    <InlineBanner tone="warning" layout="inline" title="Some figures are incomplete">
      <ul className="list-disc pl-4">
        {errs.map((e) => (
          <li key={e}>{e}</li>
        ))}
      </ul>
    </InlineBanner>
  );
}
