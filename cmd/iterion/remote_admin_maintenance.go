package main

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/spf13/cobra"
)

// remote admin maintenance — the launch fence: while it is armed, every new
// launch is refused 503 `maintenance_fence` (a super-admin and the resume of
// an existing run pass it), and every signed-in studio user sees a banner
// with its reason.

const maintenancePath = "/api/admin/settings/maintenance"

func newRemoteAdminMaintenanceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "maintenance",
		Short: "Read, arm or lift the maintenance fence on new launches (super-admin)",
		Long: `Read, arm or lift the maintenance fence.

While the fence is armed every NEW launch is refused with HTTP 503
` + "`maintenance_fence`" + ` — HTTP, board, trigger, webhook and schedule admissions, and
forks. Runs already admitted keep running and may resume: this is not a
runner drain. A super-admin's own launches pass it. Every signed-in studio
user sees a banner with the reason while it is armed.

  iterion remote admin maintenance status
  iterion remote admin maintenance fence --reason "v8 migration, change CHG-123"
  iterion remote admin maintenance lift --reason "migration done"

A reason is required on both writes: the server records it with the
change, stamps the time and the author, and audits it.`,
	}
	cmd.AddCommand(newRemoteAdminMaintenanceStatusCmd(), newRemoteAdminMaintenanceFenceCmd(), newRemoteAdminMaintenanceLiftCmd())
	return cmd
}

// maintenanceWrite is the PUT body: the boolean is always sent, never
// omitted, because the server refuses a write that leaves it implicit.
type maintenanceWrite struct {
	FenceLaunches bool   `json:"fence_launches"`
	Reason        string `json:"reason"`
}

// setMaintenanceFence writes the fence state with the operator's reason,
// refusing a blank one before any request.
func setMaintenanceFence(ctx context.Context, c *cli.RemoteClient, p *cli.Printer, fence bool, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("--reason must not be blank: the server records it with the change, and every studio user reads it while the fence is armed")
	}
	if !utf8.ValidString(reason) {
		return fmt.Errorf("--reason is not valid UTF-8 — it would be silently rewritten on the way out")
	}
	var rec platformcfg.Maintenance
	raw, err := c.Call(ctx, "PUT", maintenancePath, maintenanceWrite{FenceLaunches: fence, Reason: reason}, &rec)
	if err != nil {
		return err
	}
	printMaintenance(p, raw, rec)
	return nil
}

// printMaintenance renders the stored record: the server's JSON as sent in
// --json mode, a summary otherwise.
func printMaintenance(p *cli.Printer, raw []byte, rec platformcfg.Maintenance) {
	if p.Format == cli.OutputJSON {
		cli.PrintRemoteJSON(p, raw)
		return
	}
	p.Header("maintenance fence")
	if rec.FenceLaunches {
		p.KV("fence", "armed — new launches are refused (503 maintenance_fence)")
	} else {
		p.KV("fence", "disarmed — new launches are admitted")
	}
	if rec.UpdatedAt.IsZero() {
		p.KV("since", "never set")
	} else {
		p.KV("since", rec.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if rec.Reason != "" {
		p.KV("reason", rec.Reason)
	}
	if rec.UpdatedBy != "" {
		p.KV("by", rec.UpdatedBy)
	}
}

func init() { remoteAdminCmd.AddCommand(newRemoteAdminMaintenanceCmd()) }
