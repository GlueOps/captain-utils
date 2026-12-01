// Package upgrade holds the Helm release flows of the captain_utils menu:
// glueops-platform (pinned and "custom" local chart), argocd and calico. ArgoCD's
// CRDs come from the platform-crds bundle (the crds step), never from these flows.
// Messages, prompts and their order are the bash menu's.
package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/glueops/captain-utils/internal/captain"
	"github.com/glueops/captain-utils/internal/helmx"
	"github.com/glueops/captain-utils/internal/ui"
)

// Helm is what the flows need from helmx.Client.
type Helm interface {
	RepoUpdate(ctx context.Context, names ...string) error
	RepoAdd(name, url string) error
	Diff(ctx context.Context, r helmx.Release, opts helmx.DiffOptions, w io.Writer) (bool, error)
	ReleaseExists(ctx context.Context, r helmx.Release) (bool, error)
	Upgrade(ctx context.Context, r helmx.Release) (*helmx.Result, error)
}

// Kube is what the flows need from kube.Client.
type Kube interface {
	DeleteDaemonSet(ctx context.Context, namespace, name string) (bool, error)
}

// Deps is everything a flow uses.
type Deps struct {
	Helm    Helm
	Kube    Kube
	Prompt  ui.Prompter
	P       *ui.Printer
	Repo    captain.Repo
	Yes     bool // --yes: confirmations answer yes
	Color   bool // colour the helm diff
	GitInfo func(dir string) string
	// Result, when set, collects what the flow did for -o json. The flow then keeps the helm
	// diff out of the output and the pager: it goes into Result.Diff.
	Result *Result
	// NoDiff (-o json --no-diff) leaves the diff text out of Result: Changed and DiffLines remain.
	NoDiff bool
	// PathPrefill starts the local-directory prompt (PLATFORM_CHART_DIR_PREFILL).
	PathPrefill string
}

// errNeedFlag is returned when a flow needs a choice and has no terminal to ask on: the
// command line has to make it, so it is a usage error.
func errNeedFlag(what, flag string) error {
	return ui.Usage(fmt.Errorf("cannot %s: %w (pass %s)", what, ui.ErrNoTerminal, flag))
}

// confirm asks title; only the --yes flag answers for the operator (see ui.Confirm).
func (d *Deps) confirm(title string) error { return ui.Confirm(d.Prompt, d.P, d.Yes, title) }

func (d *Deps) choose(title, flag string, options ...string) (string, error) {
	return d.Prompt.Choose(title, options...)
}

// showDiff renders the helm diff and pages it (or prints it with diffOnly).
func (d *Deps) showDiff(ctx context.Context, r helmx.Release, diffOnly bool, out io.Writer) error {
	var buf bytes.Buffer
	d.Result.release(r)
	// Helm's repo update and dry-run render never read the context: a Ctrl-C during them would
	// otherwise go unnoticed until the upgrade, which then starts on a cancelled context.
	if err := ctx.Err(); err != nil {
		return err
	}
	changed, err := d.Helm.Diff(ctx, r, helmx.DiffOptions{Color: d.Color}, &buf)
	if err != nil {
		return err
	}
	if d.Result != nil {
		d.Result.Changed, d.Result.DiffLines = &changed, strings.Count(buf.String(), "\n")
		if !d.NoDiff {
			d.Result.Diff = buf.String()
		}
		if diffOnly {
			d.Result.Action = ActionDiff
		}
	}
	// the diff is recorded (a -o json result says what it found), but nothing is shown or asked
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case d.Result != nil:
		// -o json: the diff is in the result, nothing to page. But an operator who is about to be
		// asked sees it on stderr (out), or the confirm would be answered blind.
		if !changed {
			d.P.Note("helm diff: no changes for %s in %s", r.Name, r.Namespace)
		} else if !diffOnly && !d.Yes && d.Prompt.Interactive() {
			if _, err := out.Write(buf.Bytes()); err != nil {
				return err
			}
		}
	case !changed:
		d.P.Note("helm diff: no changes for %s in %s", r.Name, r.Namespace)
	case diffOnly:
		if _, err := out.Write(buf.Bytes()); err != nil {
			return err
		}
	default:
		if err := d.Prompt.Pager(buf.String()); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.P.Highlight("✅ Diff complete.")
	return nil
}

// ErrStillApplying is wrapped around an upgrade that was interrupted once helm had started it.
// Helm's SDK returns "context canceled" at once but its upgrade goroutine keeps applying the
// manifests until the process exits (the helm CLI relies on that), so the cancellation did not
// stop anything: a caller that outlives the command (the menu) must exit instead of carrying on.
var ErrStillApplying = errors.New("interrupted after helm started applying the release: it may be half-applied (check helm status / helm history before re-running)")

func (d *Deps) upgrade(ctx context.Context, r helmx.Release, out io.Writer) error {
	// An interrupt that arrived before this point (a signal during a --yes run's diff, a SIGTERM
	// while the pager or the confirm was on screen) must not start helm at all: once started, the
	// SDK keeps applying (see ErrStillApplying).
	if err := ctx.Err(); err != nil {
		return err
	}
	d.P.Highlight("The following commands will be executed:")
	d.P.Note("+ %s", r.Command())
	d.Result.release(r)
	res, err := d.Helm.Upgrade(ctx, r)
	if err != nil {
		if d.Result != nil {
			d.Result.Action = ActionFailed // the upgrade was attempted: the release may be half-changed
		}
		if ctx.Err() != nil {
			err = fmt.Errorf("%w: %w", ErrStillApplying, err)
		}
		return err
	}
	verb := ActionUpgraded
	if res.Installed {
		verb = ActionInstalled
	}
	if d.Result != nil {
		d.Result.Action, d.Result.Status, d.Result.Revision, d.Result.Notes = verb, res.Status, res.Revision, res.Notes
	}
	fmt.Fprintf(out, "Release %q has been %s. Happy Helming!\nNAME: %s\nNAMESPACE: %s\nSTATUS: %s\nREVISION: %d\n", res.Name, verb, res.Name, res.Namespace, res.Status, res.Revision)
	if res.Notes != "" {
		fmt.Fprintf(out, "NOTES:\n%s\n", res.Notes)
	}
	return nil
}
