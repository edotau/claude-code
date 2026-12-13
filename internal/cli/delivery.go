package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

func (p *planLanes) checkpoint(key ids.OrderKey) string {
	repo := fmt.Sprintf("%x", sha256.Sum256([]byte(p.repo)))
	return filepath.Join(filepath.Dir(p.store.Dir()), "deliveries", repo, string(p.doc.ID), string(key)+".json")
}

func (p *planLanes) evidence(ord subagents.Order) (subagents.OrderEvidence, error) {
	ord.Status, ord.Predecessors = "", nil
	raw, err := json.Marshal(ord)
	if err != nil {
		return subagents.OrderEvidence{}, err
	}
	identity := fmt.Sprintf("%x", sha256.Sum256(raw))
	item := subagents.OrderEvidence{Schema: 1, Key: ord.Key, Identity: identity, Collector: p.collector.Branch}
	raw, err = os.ReadFile(p.checkpoint(ord.Key))
	if errors.Is(err, os.ErrNotExist) {
		return item, nil
	}
	if err != nil {
		return item, err
	}
	var saved subagents.OrderEvidence
	if err := json.Unmarshal(raw, &saved); err != nil {
		return item, err
	}
	if saved.Schema != 1 || saved.Identity != identity || saved.Key != ord.Key || saved.Collector != item.Collector {
		if saved.Pending || saved.Schema != 1 {
			return item, fmt.Errorf("order %s: inspect unmatched delivery checkpoint %s", ord.Key, p.checkpoint(ord.Key))
		}
		return item, nil
	}
	return saved, nil
}

func (p *planLanes) saveEvidence(item subagents.OrderEvidence) error {
	path := p.checkpoint(item.Key)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, raw, 0o600)
}

func (p *planLanes) completeOrder(item subagents.OrderEvidence) error {
	if err := p.saveEvidence(item); err != nil {
		return err
	}
	if err := plan.Tick(p.doc.Path, string(item.Key), item.Commit, ""); err != nil {
		return fmt.Errorf("tick %s: %w", item.Key, err)
	}
	item.Pending = false
	return p.saveEvidence(item)
}

func (p *planLanes) recoverDelivery(ctx context.Context, item subagents.OrderEvidence) error {
	name := p.doc.ID.Lane(item.Key)
	if item.Commit == "" {
		receipt, found, err := gitx.ReadReceipt(ctx, p.repo, gitx.LandedRef(name))
		if err != nil {
			return err
		}
		if !found || receipt.Lane != name || receipt.Result != status.LandLanded || receipt.TipOID != item.Tip || item.Tip == "" {
			return fmt.Errorf("order %s: delivery uncertain; inspect lane %s before retrying", item.Key, name)
		}
		item.Commit = receipt.TipOID
	}
	ok, err := gitx.IsAncestor(ctx, p.repo, item.Commit, "refs/heads/"+p.collector.Branch)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("order %s: collector lacks delivery %s", item.Key, item.Commit)
	}
	return p.completeOrder(item)
}

func (p *planLanes) prepareOrder(ctx context.Context, ord subagents.Order, deps []ids.OrderKey) (subagents.Order, bool, error) {
	item, err := p.evidence(ord)
	if err != nil {
		return ord, false, err
	}
	if item.Pending {
		return ord, true, p.recoverDelivery(ctx, item)
	}
	for _, key := range deps {
		task := p.tasks[key]
		prior, err := p.evidence(task.Order())
		if err != nil {
			return ord, false, err
		}
		if task.SHA != "" && !strings.HasPrefix(prior.Commit, task.SHA) {
			prior = subagents.OrderEvidence{Schema: 1, Key: key, Commit: task.SHA}
		}
		if prior.Commit == "" {
			continue
		}
		ok, err := gitx.IsAncestor(ctx, p.repo, prior.Commit, "refs/heads/"+p.collector.Branch)
		if err != nil {
			return ord, false, err
		}
		if ok {
			ord.Predecessors = append(ord.Predecessors, prior)
		}
	}
	return ord, false, nil
}

func deliverySummary(item *subagents.OrderEvidence, ord subagents.Order, completion subagents.Completion) {
	item.Pending, item.Tip, item.Commit = true, "", ""
	scrubber := redact.NewScrubber()
	clean := func(value string) string {
		return textx.Truncate(strings.Join(strings.Fields(scrubber.String(value)), " "), 400)
	}
	item.Check, item.Summary, item.Unfixed, item.Decisions = clean(ord.Verify), "", nil, nil
	if report := completion.Handback; report != nil {
		item.Summary = clean(report.Summary)
		for _, issue := range report.Unfixed[:min(4, len(report.Unfixed))] {
			item.Unfixed = append(item.Unfixed, clean(issue))
		}
		for _, ch := range report.Changes {
			if len(item.Decisions) >= 4 {
				break
			}
			a := strings.TrimSpace(ch.Assumption)
			if a == "" {
				continue
			}
			if ch.File != "" {
				item.Decisions = append(item.Decisions, clean(ch.File+": "+a))
			} else {
				item.Decisions = append(item.Decisions, clean(a))
			}
		}
	}
}
