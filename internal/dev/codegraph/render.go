package codegraph

import (
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strings"
)

// VizNode is one box in a rendered partition or plan dependency graph.
type VizNode struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Group    string   `json:"group,omitempty"`
	Subtitle string   `json:"subtitle,omitempty"`
	Wave     int      `json:"wave,omitempty"`
	IsHub    bool     `json:"hub,omitempty"`
	Details  []string `json:"details,omitempty"`
	Callers  []string `json:"callers,omitempty"`
}

// VizEdge is one directed link between two VizNodes.
type VizEdge struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Label  string `json:"label,omitempty"`
	Weight int    `json:"weight,omitempty"`
	Dashed bool   `json:"dashed,omitempty"`
	IsHub  bool   `json:"hub,omitempty"`
}

// VizGraph is a format-independent graph rendered to mermaid, dot, or standalone interactive html.
type VizGraph struct {
	Title   string    `json:"title"`
	Summary string    `json:"summary,omitempty"`
	Nodes   []VizNode `json:"nodes"`
	Edges   []VizEdge `json:"edges"`
	Warning string    `json:"warning,omitempty"` // e.g. a truncated index: every renderer shows it visibly
}

// RenderViz formats g as "mermaid", "dot", or standalone interactive "html".
func RenderViz(g VizGraph, format string) (string, error) {
	f, err := ValidateVizFormat(format)
	if err != nil {
		return "", err
	}
	switch f {
	case "mermaid":
		return renderMermaid(g), nil
	case "dot":
		return renderDOT(g), nil
	default:
		return renderHTML(g)
	}
}

// ValidateVizFormat returns the normalized format, or an error naming the supported ones.
func ValidateVizFormat(format string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(format))
	switch f {
	case "mermaid", "dot", "html":
		return f, nil
	}
	return "", fmt.Errorf("unsupported viz format %q (use mermaid, dot, or html)", format)
}

func renderMermaid(g VizGraph) string {
	var b strings.Builder
	b.WriteString("flowchart LR\n")
	if g.Warning != "" {
		fmt.Fprintf(&b, "  %%%% warning: %s\n", sanitizeLabel(g.Warning))
		// vizWarningID cannot collide with safeID output: safeID emits '_' only in "n_" prefixes and "_xHH_" escapes.
		fmt.Fprintf(&b, "  %s[%q]\n", vizWarningID, "⚠ "+mermaidLabel(g.Warning))
		fmt.Fprintf(&b, "  classDef warn fill:#fee2e2,stroke:#b91c1c,stroke-width:2px,color:#7f1d1d\n  class %s warn\n", vizWarningID)
	}
	writeMermaidGroups(&b, g.Nodes)
	hasNonHub := slices.ContainsFunc(g.Edges, func(e VizEdge) bool { return !e.IsHub })
	for _, e := range g.Edges {
		if e.IsHub && hasNonHub {
			continue // hub fan-in edges clutter Mermaid; Wave-1 hub subgraph already isolates them
		}
		arrow := "-->"
		if e.Dashed {
			arrow = "-.->"
		}
		if e.Label != "" {
			fmt.Fprintf(&b, "  %s %s|%q| %s\n", safeID(e.From), arrow, mermaidLabel(e.Label), safeID(e.To))
		} else {
			fmt.Fprintf(&b, "  %s %s %s\n", safeID(e.From), arrow, safeID(e.To))
		}
	}
	b.WriteString("  classDef hub fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f\n")
	for _, n := range g.Nodes {
		if n.IsHub {
			fmt.Fprintf(&b, "  class %s hub\n", safeID(n.ID))
		}
	}
	return b.String()
}

func writeMermaidGroups(b *strings.Builder, nodes []VizNode) {
	groups, order := groupVizNodes(nodes)
	for i, grp := range order {
		if grp != "" {
			fmt.Fprintf(b, "  subgraph sg_%d[%q]\n", i+1, mermaidLabel(grp))
		}
		for _, n := range groups[grp] {
			lbl := mermaidLabel(n.Label)
			if n.Subtitle != "" {
				lbl += "<br/>" + mermaidLabel(n.Subtitle) // Mermaid does not decode \n in quoted labels
			}
			indent := "  "
			if grp != "" {
				indent = "    "
			}
			fmt.Fprintf(b, "%s%s[%q]\n", indent, safeID(n.ID), lbl)
		}
		if grp != "" {
			b.WriteString("  end\n")
		}
	}
}

func renderDOT(g VizGraph) string {
	var b strings.Builder
	fmt.Fprintf(&b, "digraph %q {\n  rankdir=LR;\n  node [shape=box, style=\"rounded,filled\", fillcolor=\"#f8fafc\", fontname=\"Helvetica\"];\n", g.Title)
	groups, order := groupVizNodes(g.Nodes)
	for i, grp := range order {
		if grp != "" {
			fmt.Fprintf(&b, "  subgraph cluster_%d {\n    label=%q;\n    style=dashed;\n", i+1, grp)
		}
		for _, n := range groups[grp] {
			lbl := n.Label
			if n.Subtitle != "" {
				lbl += "\n" + n.Subtitle // %q turns the real newline into DOT's \n line break
			}
			extra := ""
			if n.IsHub {
				extra = ", fillcolor=\"#fef3c7\", color=\"#d97706\""
			}
			fmt.Fprintf(&b, "    %q [label=%q%s];\n", n.ID, lbl, extra)
		}
		if grp != "" {
			b.WriteString("  }\n")
		}
	}
	for _, e := range g.Edges {
		style := "solid"
		if e.Dashed || e.IsHub {
			style = "dashed"
		}
		fmt.Fprintf(&b, "  %q -> %q [label=%q, style=%s];\n", e.From, e.To, e.Label, style)
	}
	writeDOTWarning(&b, g.Warning)
	b.WriteString("}\n")
	return b.String()
}

// writeDOTWarning sets the root graph label last, so cluster subgraphs do not inherit it.
func writeDOTWarning(b *strings.Builder, warning string) {
	if warning != "" {
		fmt.Fprintf(b, "  label=%q;\n  labelloc=t;\n  fontcolor=\"#b91c1c\";\n", "⚠ "+warning)
	}
}

func groupVizNodes(nodes []VizNode) (map[string][]VizNode, []string) {
	groups := map[string][]VizNode{}
	var order []string
	for _, n := range nodes {
		if _, ok := groups[n.Group]; !ok {
			order = append(order, n.Group)
		}
		groups[n.Group] = append(groups[n.Group], n)
	}
	return groups, order
}

// vizWarningID is the Mermaid node holding VizGraph.Warning.
const vizWarningID = "viz_warning"

// mermaidReserved are Mermaid keywords that break parsing when used as a bare node ID.
var mermaidReserved = map[string]bool{
	"end": true, "subgraph": true, "class": true, "classdef": true, "style": true, "linkstyle": true,
	"click": true, "call": true, "href": true, "graph": true, "flowchart": true, "direction": true, "default": true,
}

// safeID maps id injectively to a Mermaid ID: non-alphanumeric bytes (even '_') become _xHH_; "n_" guards keywords.
func safeID(id string) string {
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		c := id[i]
		if isASCIIAlnum(c) {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "_x%02X_", c)
	}
	s := b.String()
	if s == "" || (s[0] >= '0' && s[0] <= '9') || mermaidReserved[strings.ToLower(s)] {
		return "n_" + s
	}
	return s
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

var labelReplacer = strings.NewReplacer("\"", "'", "\n", " ", "\r", "")

var mermaidEntities = strings.NewReplacer("#", "#35;", "&", "#amp;", "<", "#lt;", ">", "#gt;")

func sanitizeLabel(s string) string {
	return labelReplacer.Replace(s)
}

// mermaidLabel sanitizes s and escapes characters Mermaid would parse as HTML or entities.
func mermaidLabel(s string) string {
	return mermaidEntities.Replace(sanitizeLabel(s))
}

func renderHTML(g VizGraph) (string, error) {
	data, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	title := html.EscapeString(g.Title)
	summary := html.EscapeString(g.Summary)
	warn := ""
	if g.Warning != "" {
		warn = `<div class="warn" role="alert">⚠ ` + html.EscapeString(g.Warning) + `</div>`
	}
	return fmt.Sprintf(vizHTMLTemplate, title, title, summary, warn, string(data)), nil
}

const vizHTMLTemplate = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>%s</title>
<style>
:root{--bg:#0f172a;--panel:#1e293b;--border:#334155;--text:#e2e8f0;--muted:#94a3b8;--accent:#38bdf8;--hub:#f59e0b;--hubBg:#451a03}
*{box-sizing:border-box}
body{margin:0;font-family:ui-sans-serif,system-ui,-apple-system,sans-serif;background:var(--bg);color:var(--text);display:flex;flex-direction:column;height:100vh}
header{padding:12px 18px;border-bottom:1px solid var(--border);display:flex;gap:16px;align-items:center;flex-wrap:wrap;background:var(--panel)}
header h1{margin:0;font-size:15px;font-weight:600}
header .summary{font-size:12px;color:var(--muted)}
.controls{margin-left:auto;display:flex;gap:12px;align-items:center;font-size:12px}
.controls input[type=search]{background:var(--bg);color:var(--text);border:1px solid var(--border);border-radius:6px;padding:5px 9px;font-size:12px;width:190px}
.controls label{display:flex;align-items:center;gap:5px;cursor:pointer;user-select:none}
main{flex:1;display:flex;min-height:0}
#canvas{flex:1;overflow:auto;position:relative}
svg{width:100%%;height:100%%;min-width:920px;min-height:620px;display:block}
aside{width:320px;border-left:1px solid var(--border);background:var(--panel);padding:14px;overflow:auto;font-size:12px}
aside h2{margin:0 0 6px;font-size:14px}
aside .meta{color:var(--muted);margin-bottom:12px}
aside h3{margin:12px 0 4px;font-size:11px;text-transform:uppercase;letter-spacing:.05em;color:var(--muted)}
aside ul{margin:0;padding-left:16px;line-height:1.5}
.node{cursor:pointer}
.node rect{fill:#1e293b;stroke:#475569;stroke-width:1.5;rx:8;transition:stroke .15s,opacity .15s}
.node.hub rect{fill:var(--hubBg);stroke:var(--hub);stroke-width:2}
.node.selected rect,.node:hover rect{stroke:var(--accent);stroke-width:2.5}
.node.dim{opacity:.25}
.edge{fill:none;stroke:#64748b;stroke-opacity:.55;transition:stroke-opacity .15s,stroke .15s}
.edge.hub{stroke:var(--hub);stroke-dasharray:4 4;stroke-opacity:.35}
.edge.dashed{stroke-dasharray:5 4;stroke:#a78bfa}
.edge.hi{stroke:var(--accent);stroke-opacity:.95}
.edge.dim{stroke-opacity:.07}
.edge-lbl{font-size:10px;fill:var(--muted);pointer-events:none}
.warn{padding:10px 18px;background:#7f1d1d;color:#fee2e2;border-bottom:2px solid #ef4444;font-size:13px;font-weight:600}
.group-lbl{font-size:11px;font-weight:600;fill:var(--muted);text-transform:uppercase;letter-spacing:.06em}
</style>
</head>
<body>
<header>
  <div><h1>%s</h1><div class="summary">%s</div></div>
  <div class="controls">
    <input id="q" type="search" placeholder="Filter nodes / dirs...">
    <label><input id="showHubs" type="checkbox"> Show hub edges</label>
  </div>
</header>
%s
<main>
  <div id="canvas"><svg id="svg" viewBox="0 0 1120 720"></svg></div>
  <aside id="info"><h2>Click a node</h2><div class="meta">Select any partition or task to inspect owned paths, callers, and cross-edges.</div></aside>
</main>
<script>
const G = %s;
const svg = document.getElementById('svg');
const info = document.getElementById('info');
const qInput = document.getElementById('q');
const hubToggle = document.getElementById('showHubs');
let selected = null;

function layout(nodes) {
  const groups = [];
  const byG = new Map();
  for (const n of nodes) {
    const k = n.group || 'Partitions';
    if (!byG.has(k)) { byG.set(k, []); groups.push(k); }
    byG.get(k).push(n);
  }
  const pos = new Map();
  const cols = Math.max(groups.length, 1);
  const colW = Math.max(290, Math.floor(1040 / cols));
  let maxY = 120;
  groups.forEach((g, ci) => {
    const list = byG.get(g);
    const x = 40 + ci * colW;
    list.forEach((n, ri) => {
      const y = 64 + ri * 74;
      pos.set(n.id, { x, y, w: 230, h: 52, col: ci, group: g });
      maxY = Math.max(maxY, y + 88);
    });
  });
  return { groups, byG, pos, w: Math.max(1080, 80 + cols * colW), h: Math.max(540, maxY) };
}

function el(tag, attrs, text) {
  const e = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(attrs || {})) e.setAttribute(k, String(v));
  if (text != null) e.textContent = text;
  return e;
}

function render() {
  const q = qInput.value.trim().toLowerCase();
  const showHubs = hubToggle.checked;
  const L = layout(G.nodes || []);
  svg.setAttribute('viewBox', '0 0 ' + L.w + ' ' + L.h);
  svg.style.width = L.w + 'px';
  svg.style.height = L.h + 'px';
  svg.innerHTML = '';
  const defs = el('defs');
  const m = el('marker', { id: 'arr', viewBox: '0 0 10 10', refX: 9, refY: 5, markerWidth: 6, markerHeight: 6, orient: 'auto-start-reverse' });
  m.appendChild(el('path', { d: 'M 0 1 L 10 5 L 0 9 z', fill: '#64748b' }));
  defs.appendChild(m);
  const clip = el('clipPath', { id: 'nclip' });
  clip.appendChild(el('rect', { width: 230, height: 52 }));
  defs.appendChild(clip);
  svg.appendChild(defs);

  L.groups.forEach((g, ci) => {
    svg.appendChild(el('text', { x: 40 + ci * Math.max(290, Math.floor(1040 / Math.max(L.groups.length, 1))), y: 36, class: 'group-lbl' }, g));
  });

  const matched = new Set();
  for (const n of G.nodes || []) {
    const hay = [n.id, n.label, n.subtitle || '', ...(n.details || []), ...(n.callers || [])].join(' ').toLowerCase();
    if (!q || hay.includes(q)) matched.add(n.id);
  }
  const connected = new Set(selected ? [selected] : []);
  const visEdges = (G.edges || []).filter(e => showHubs || !e.hub);
  if (selected) {
    for (const e of visEdges) {
      if (e.from === selected) connected.add(e.to);
      if (e.to === selected) connected.add(e.from);
    }
  }

  renderEdges(L, visEdges);
  renderNodes(L, q, matched, connected);
}

function renderEdges(L, visEdges) {
  for (const e of visEdges) {
    const a = L.pos.get(e.from), b = L.pos.get(e.to);
    if (!a || !b) continue;
    const sameCol = a.col === b.col;
    const x1 = sameCol ? a.x + a.w : (a.x < b.x ? a.x + a.w : a.x);
    const y1 = a.y + a.h / 2;
    const x2 = sameCol ? b.x + b.w : (a.x < b.x ? b.x : b.x + b.w);
    const y2 = b.y + b.h / 2;
    const dx = sameCol ? 55 + Math.abs(y2 - y1) * 0.22 : (x2 - x1) * 0.45;
    const d = sameCol
      ? 'M ' + x1 + ' ' + y1 + ' C ' + (x1 + dx) + ' ' + y1 + ', ' + (x2 + dx) + ' ' + y2 + ', ' + x2 + ' ' + y2
      : 'M ' + x1 + ' ' + y1 + ' C ' + (x1 + dx) + ' ' + y1 + ', ' + (x2 - dx) + ' ' + y2 + ', ' + x2 + ' ' + y2;
    const isHi = selected && (e.from === selected || e.to === selected);
    const isDim = selected && !isHi;
    const cls = ['edge', e.hub ? 'hub' : '', e.dashed ? 'dashed' : '', isHi ? 'hi' : '', isDim ? 'dim' : ''].filter(Boolean).join(' ');
    const sw = Math.min(4.5, 1.1 + Math.log2(Math.max(1, e.weight || 1)) * 0.65);
    svg.appendChild(el('path', { d, class: cls, 'stroke-width': sw.toFixed(1), 'marker-end': 'url(#arr)' }));
    if (e.label && (!selected || isHi)) {
      const mx = sameCol ? x1 + dx * 0.72 : (x1 + x2) / 2;
      const my = (y1 + y2) / 2 - 4;
      svg.appendChild(el('text', { x: mx, y: my, class: 'edge-lbl', 'text-anchor': 'middle' }, e.label));
    }
  }
}

function renderNodes(L, q, matched, connected) {
  for (const n of G.nodes || []) {
    const p = L.pos.get(n.id);
    const dim = (q && !matched.has(n.id)) || (selected && !connected.has(n.id));
    const cls = ['node', n.hub ? 'hub' : '', selected === n.id ? 'selected' : '', dim ? 'dim' : ''].filter(Boolean).join(' ');
    const grp = el('g', { class: cls, transform: 'translate(' + p.x + ',' + p.y + ')' });
    grp.appendChild(el('title', {}, n.label + (n.subtitle ? '\n' + n.subtitle : '')));
    grp.appendChild(el('rect', { width: p.w, height: p.h }));
    grp.appendChild(el('text', { x: 11, y: 21, 'clip-path': 'url(#nclip)', fill: '#f8fafc', 'font-size': 12, 'font-weight': 600 }, n.label));
    if (n.subtitle) grp.appendChild(el('text', { x: 11, y: 39, 'clip-path': 'url(#nclip)', fill: '#94a3b8', 'font-size': 11 }, n.subtitle));
    grp.addEventListener('click', () => { selected = selected === n.id ? null : n.id; showInfo(n); render(); });
    svg.appendChild(grp);
  }
}

function showInfo(n) {
  if (!selected) {
    info.innerHTML = '<h2>Click a node</h2><div class="meta">Select any partition or task to inspect owned paths, callers, and cross-edges.</div>';
    return;
  }
  const inc = (G.edges || []).filter(e => e.to === n.id);
  const out = (G.edges || []).filter(e => e.from === n.id);
  const esc = s => String(s).replace(/[&<>]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;' }[c]));
  const list = items => items && items.length ? '<ul>' + items.map(x => '<li>' + esc(x) + '</li>').join('') + '</ul>' : '<div class="meta">none</div>';
  info.innerHTML = '<h2>' + esc(n.label) + '</h2>'
    + '<div class="meta">' + esc(n.subtitle || '') + (n.group ? ' · ' + esc(n.group) : '') + '</div>'
    + '<h3>Outgoing edges (' + out.length + ')</h3>' + list(out.map(e => e.to + (e.label ? ' (' + e.label + ')' : '') + (e.hub ? ' [hub]' : '')))
    + '<h3>Incoming edges (' + inc.length + ')</h3>' + list(inc.map(e => e.from + (e.label ? ' (' + e.label + ')' : '') + (e.hub ? ' [hub]' : '')))
    + '<h3>Owned dirs / files (' + (n.details || []).length + ')</h3>' + list((n.details || []).slice(0, 30))
    + '<h3>External callers (' + (n.callers || []).length + ')</h3>' + list((n.callers || []).slice(0, 30));
}

qInput.addEventListener('input', render);
hubToggle.addEventListener('change', render);
render();
</script>
</body>
</html>
`
