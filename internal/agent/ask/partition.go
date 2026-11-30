package ask

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/agent/pack"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/plans"
)

// partitionMode handles `agents ask --partition-plan`: deterministic zero-LLM subtree planning & manifest emission.
func (r *askRun) partitionMode() (int, bool) {
	if !r.f.partitionPlan {
		return 0, false
	}
	root, err := partitionRoot(r.f.workdir)
	if err != nil {
		return r.fail(err, 1)
	}
	plan, err := pack.BuildPartitionPlan(r.ctx, root, splitCommaTrim(r.f.dirs), pack.PartitionOptions{})
	if err != nil {
		return r.fail(err, 1)
	}
	task := cmp.Or(strings.TrimSpace(strings.Join(r.pos, " ")),
		"Scout assigned partition chunks bottom-up and return a verified SubtreeIndex handback.")
	if r.f.emitDir != "" {
		if err := emitPartitionBundle(r.f.emitDir, plan, r.conf.name, task); err != nil {
			return r.fail(err, 1)
		}
	}
	return r.writePartitionOutput(plan), true
}

func partitionRoot(workdir string) (string, error) {
	if workdir != "" {
		return workdir, nil
	}
	return os.Getwd()
}

func splitCommaTrim(raw string) []string {
	var out []string
	for d := range strings.SplitSeq(raw, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

func (r *askRun) writePartitionOutput(plan pack.PartitionPlan) int {
	w := r.out
	if w == nil {
		w = os.Stdout
	}
	if r.f.format == helptext.JSON {
		if err := helptext.WriteJSON(w, plan); err != nil {
			code, _ := r.fail(err, 1)
			return code
		}
		return 0
	}
	fmt.Fprintf(w, "partition plan %s: strategy=%s pruned_dirs=%d depth=%d workers=%d\n",
		plan.ID, plan.Strategy, plan.PrunedDirs, plan.Depth, plan.Workers)
	for _, p := range plan.Partitions {
		fmt.Fprintf(w, "  %s roots=%s files=%d lines=%d chunks=%d\n",
			p.ID, strings.Join(p.Roots, ","), len(p.Files), p.SourceLines, len(p.Chunks))
	}
	if r.f.emitDir != "" {
		fmt.Fprintf(w, "emitted: %s/{plan.json,ask.jsonl,waves.jsonl}\n", r.f.emitDir)
	}
	return 0
}

// emitPartitionBundle writes plan.json, per-partition chunk sidecars, ask.jsonl (--batch), and waves.jsonl (--waves).
func emitPartitionBundle(dir string, plan pack.PartitionPlan, agentName, task string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	rawPlan, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), append(rawPlan, '\n'), 0o600); err != nil {
		return err
	}
	var askBuf, waveBuf bytes.Buffer
	for i, p := range plan.Partitions {
		chunkPath := filepath.Join(dir, fmt.Sprintf("chunks-%s.json", p.ID))
		cb, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(chunkPath, append(cb, '\n'), 0o600); err != nil {
			return err
		}
		prompt := partitionWorkerPrompt(task, p, chunkPath)
		if err := encodeBatchRow(&askBuf, p, agentName, plan.Root, prompt); err != nil {
			return err
		}
		if err := encodeWaveRow(&waveBuf, i+1, p, agentName, prompt); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "ask.jsonl"), askBuf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "waves.jsonl"), waveBuf.Bytes(), 0o600)
}

func partitionWorkerPrompt(task string, p pack.Partition, chunkPath string) string {
	return fmt.Sprintf("%s\n\nPartition: %s (roots: %s; %d files, %d chunks).\nRead chunk manifest: %s\n"+
		"Traverse directories post-order (deepest leaves first) and cite every entry as [file:symbol].",
		task, p.ID, strings.Join(p.Roots, ", "), len(p.Files), len(p.Chunks), chunkPath)
}

func encodeBatchRow(buf *bytes.Buffer, p pack.Partition, agentName, root, prompt string) error {
	row := struct {
		ID      string   `json:"id"`
		Agent   string   `json:"agent,omitempty"`
		Prompt  string   `json:"prompt"`
		Workdir string   `json:"workdir"`
		Own     []string `json:"own,omitempty"`
	}{ID: p.ID, Agent: agentName, Prompt: prompt, Workdir: root, Own: p.Roots}
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if len(b) >= maxTaskLine {
		return fmt.Errorf("partition %s batch record exceeds %d bytes", p.ID, maxTaskLine)
	}
	buf.Write(b)
	buf.WriteByte('\n')
	return nil
}

func encodeWaveRow(buf *bytes.Buffer, idx int, p pack.Partition, agentName, prompt string) error {
	row := plans.WaveTask{
		Wave: 1, ID: fmt.Sprintf("1.%d", idx), Agent: agentName, Task: prompt, Owns: p.Roots,
	}
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if len(b) >= maxTaskLine {
		return fmt.Errorf("partition %s wave record exceeds %d bytes", p.ID, maxTaskLine)
	}
	buf.Write(b)
	buf.WriteByte('\n')
	return nil
}
