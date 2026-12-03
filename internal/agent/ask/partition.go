package ask

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/pack"
	"github.com/edotau/claude-code/internal/agent/waves"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
)

// defaultPartitionTask is the worker prompt when no task text is given.
const defaultPartitionTask = "Scout assigned partition chunks bottom-up and return a verified SubtreeIndex handback."

// partitionMode handles `agents ask --partition-plan`: deterministic zero-LLM subtree planning & manifest emission.
func (r *askRun) partitionMode() (int, bool) {
	if !r.f.partitionPlan {
		return 0, false
	}
	root := r.f.workdir
	if root == "" {
		var err error
		if root, err = os.Getwd(); err != nil {
			return r.fail(err, 1)
		}
	}
	dirs := textutil.SplitCSV(r.f.dirs)
	if len(dirs) == 0 {
		dirs = []string{"."}
	}
	res, err := plans.Partition(root, dirs)
	if err != nil {
		return r.fail(err, 1)
	}
	w := r.out
	if w == nil {
		w = os.Stdout
	}
	ag := ""
	if r.typed("agent") {
		ag = r.conf.name
	}
	o := PartitionChunkOpts{EmitDir: r.f.emitDir, Agent: ag, Task: strings.Join(r.pos, " "), JSON: r.f.format == helptext.JSON}
	if err := PartitionChunks(w, root, res, o); err != nil {
		return r.fail(err, 1)
	}
	return 0, true
}

// PartitionChunkOpts is the output of PartitionChunks: the bundle directory, its rows' agent and task, and the format.
type PartitionChunkOpts struct {
	EmitDir, Agent, Task string
	JSON                 bool
}

// PartitionChunks chunks res under root (pack.ChunkPlan), writes the bundle to o.EmitDir if set and prints the plan.
func PartitionChunks(w io.Writer, root string, res plans.PartitionResult, o PartitionChunkOpts) error {
	plan, err := pack.ChunkPlan(root, res, 0)
	if err != nil {
		return err
	}
	if o.EmitDir != "" {
		task := cmp.Or(strings.TrimSpace(o.Task), defaultPartitionTask)
		// The printed task lines name claude too (plans.PartitionResult.Render); a waves row needs an agent.
		fallback := o.Agent
		if waves.RosterAgent(fallback) {
			fallback = agentid.Claude
		}
		if err := emitPartitionBundle(o.EmitDir, plan, fallback, task, waves.LoadRoster(o.Agent)); err != nil {
			return err
		}
	}
	if o.JSON {
		return helptext.WriteJSON(w, plan)
	}
	fmt.Fprintf(w, "partition plan %s: strategy=%s files=%d dirs=%d packages=%d workers=%d\n",
		plan.ID, plan.Strategy, plan.Counts.Files, plan.Counts.Directories, plan.Counts.Packages, plan.Workers)
	for _, p := range plan.Partitions {
		fmt.Fprintf(w, "  %s root=%s owns=%d files=%d lines=%d chunks=%d\n",
			p.ID, p.Root, len(p.Owns), len(p.Files), p.SourceLines, len(p.Chunks))
	}
	if o.EmitDir != "" {
		fmt.Fprintf(w, "emitted: %s/{plan.json,chunks-p*.json,ask.jsonl,waves.jsonl}\n", o.EmitDir)
	}
	return nil
}

// rowRoute is one bundle row's agent and route: the overlay for ask.jsonl, the provider·profile for waves.jsonl.
type rowRoute struct{ agent, overlay, profile string }

// partitionRowRoute is row i's roster worker round-robin, rotating across profiles of the same provider.
func partitionRowRoute(i int, agentName string, workers []waves.Worker, provCount map[string]int) rowRoute {
	if len(workers) == 0 {
		return rowRoute{agent: agentName}
	}
	w := workers[i%len(workers)]
	n := provCount[w.Provider]
	provCount[w.Provider] = n + 1
	return rowRoute{agent: w.Agent, overlay: w.Overlay(), profile: w.Row(n)}
}

// emitPartitionBundle writes plan.json, per-partition chunk sidecars, ask.jsonl (--batch), and waves.jsonl (--waves).
func emitPartitionBundle(dir string, plan pack.PartitionPlan, agentName, task string, workers []waves.Worker) error {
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
	provCount := map[string]int{}
	for i, p := range plan.Partitions {
		chunkPath := filepath.Join(dir, fmt.Sprintf("chunks-%s.json", p.ID))
		cb, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(chunkPath, append(cb, '\n'), 0o600); err != nil {
			return err
		}
		prompt, rt := partitionWorkerPrompt(task, p, chunkPath), partitionRowRoute(i, agentName, workers, provCount)
		if err := encodeBatchRow(&askBuf, p, rt, plan.Root, prompt); err != nil {
			return err
		}
		if err := encodeWaveRow(&waveBuf, i+1, p, rt, prompt); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "ask.jsonl"), askBuf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "waves.jsonl"), waveBuf.Bytes(), 0o600)
}

// partitionWorkerPrompt is the task, the partition's chunk manifest and the sub-orchestrator role's rules (roles.json).
func partitionWorkerPrompt(task string, p pack.Partition, chunkPath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\nPartition: %s (root: %s; %d files, %d chunks).\nRead chunk manifest: %s\n",
		task, p.ID, p.Root, len(p.Files), len(p.Chunks), chunkPath)
	role, _ := agent.RoleByID(waves.SubOrchestratorRole)
	fmt.Fprintf(&b, "\n%s flow (%s):", role.Title, role.Method)
	for _, rule := range role.Rules {
		b.WriteString("\n- ")
		b.WriteString(rule)
	}
	return b.String()
}

func encodeBatchRow(buf *bytes.Buffer, p pack.Partition, rt rowRoute, root, prompt string) error {
	row := struct {
		ID      string          `json:"id"`
		Agent   string          `json:"agent,omitempty"`
		Overlay json.RawMessage `json:"overlay,omitempty"`
		Prompt  string          `json:"prompt"`
		Workdir string          `json:"workdir"`
		Own     []string        `json:"own,omitempty"`
	}{ID: p.ID, Agent: rt.agent, Overlay: json.RawMessage(rt.overlay), Prompt: prompt, Workdir: root, Own: p.Owns}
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

func encodeWaveRow(buf *bytes.Buffer, idx int, p pack.Partition, rt rowRoute, prompt string) error {
	row := plans.WaveTask{
		Wave: 1, ID: fmt.Sprintf("1.%d", idx), Agent: rt.agent, Profile: rt.profile, Task: prompt, Owns: p.Owns,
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
