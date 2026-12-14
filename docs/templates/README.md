# Templates

| File | Go source symbol | Used by |
| --- | --- | --- |
| [handback.md](handback.md) | `spawn.HandbackShape` | Written by subagents; read by SubagentStop and the parent agent. |
| [handoff.md](handoff.md) | `remember.HandoffExample` | Written by PreCompact or by hand; the next session of the `agent` CLI in this repo loads it once. |
| [note.md](note.md) | `bank.NoteExample` | Written by bank.Apply; read by memory recall and agents. |
| [brief.md](brief.md) | `subagents.Brief.Render` | Written by agents dispatch; read by the leaf agent and SubagentStart. |
| [report.md](report.md) | `memo.Report.Render + bank.RenderNote` | Written by agents as report notes; read by memory recall and subsequent agents. |
| [plan.md](plan.md) | Hand-written | Planning agents |
