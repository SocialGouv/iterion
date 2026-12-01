import { Link } from "wouter";

import type { BotSetup } from "@/api/botSetup";
import { Badge, Button, EmptyState } from "@/components/ui";
import { repoDetailPath } from "@/views/RepoDetail/repoKey";

/** Repositories: where the bot is added, and the entry of the add flow. */
export default function ReposStep({
  setup,
  addHref,
  connectHref,
}: {
  setup: BotSetup;
  /** Opens the add-to-repo drawer on this page. */
  addHref: string;
  /** The connect wizard, coming back to the add flow. */
  connectHref: string;
}) {
  const step = setup.repositories;
  if (step.repos.length === 0 && step.forge_connections === 0) {
    return (
      <EmptyState
        title="No forge connected"
        message={
          step.needs_repo
            ? "This bot reacts to repository events. Connect GitHub or GitLab first, then add the bot to a repository."
            : "This bot does not need a repository. Connect a forge only if you want it on one."
        }
        action={
          <Link href={connectHref}>
            <Button variant="primary" size="sm">
              Connect GitHub/GitLab…
            </Button>
          </Link>
        }
      />
    );
  }
  return (
    <>
      {step.repos.length === 0 ? (
        <p className="text-xs text-fg-muted">
          {step.needs_repo
            ? "Not on any repository yet — its forge events and commands have nowhere to come from."
            : "This bot does not need a repository."}
        </p>
      ) : (
        <ul className="space-y-1">
          {step.repos.map((r) => (
            <li
              key={`${r.connection_id}::${r.repo_full_name}`}
              className="flex flex-wrap items-center gap-2 text-xs"
            >
              <Link href={repoDetailPath(r)} className="font-mono text-accent-text underline">
                {r.repo_full_name}
              </Link>
              <Badge variant="neutral" size="sm">
                {r.provider}
              </Badge>
              {r.provision_pending && (
                <Badge variant="warning" size="sm">
                  awaiting provisioning
                </Badge>
              )}
              {r.connection_status && r.connection_status !== "active" && (
                <Badge variant="warning" size="sm">
                  connection {r.connection_status}
                </Badge>
              )}
            </li>
          ))}
        </ul>
      )}
      <Link href={addHref}>
        <Button variant={step.repos.length === 0 && step.needs_repo ? "primary" : "secondary"} size="sm">
          Add to repo
        </Button>
      </Link>
    </>
  );
}
