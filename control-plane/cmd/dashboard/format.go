// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"html"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

var workloadColors = map[string]string{
	internal.WorkloadCI:  "#7c3aed",
	internal.WorkloadMCP: "#0f766e",
}

func workloadBadge(workload string, brackets bool) string {
	label := html.EscapeString(strings.ToUpper(workload))
	if brackets {
		label = "[" + label + "]"
	}
	return fmt.Sprintf(`<b style="color:%s">%s</b>`, workloadColors[workload], label)
}

func nodeLink(node string) string {
	return fmt.Sprintf(`<a href="/runners/%s">%s</a>`, html.EscapeString(url.PathEscape(node)), html.EscapeString(node))
}

func poolName(sel internal.NodeSelector) string {
	return valueOr(sel.Provider, "?") + "/" + valueOr(sel.Board, "?")
}

// shortDuration keeps the two largest units: "40s", "12m", "3h12m", "2d4h".
func shortDuration(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

func formatDeadlines(m internal.DashboardMachine, now time.Time) string {
	return fmt.Sprintf("lease %s, max %s", shortDuration(m.LeaseDeadline.Sub(now)), shortDuration(m.HardDeadline.Sub(now)))
}

func renderMachine(m internal.DashboardMachine, now time.Time) string {
	parts := []string{formatStatus(m.Status), formatTimestamp(m.CreatedAt)}
	if m.Status == string(internal.MCPMachineReady) {
		if machineIdle(m, now) {
			parts = append(parts, "(idle "+shortDuration(now.Sub(*m.LastTrafficAt))+")")
		} else {
			parts = append(parts, "(running)")
		}
	}
	node := "(unknown node)"
	if m.K8sNode != nil && *m.K8sNode != "" {
		node = nodeLink(*m.K8sNode)
	}
	parts = append(parts, html.EscapeString(m.PodName), "(node: "+node+")")
	if internal.MCPMachineStatus(m.Status).Active() {
		parts = append(parts, formatDeadlines(m, now))
	}
	return strings.Join(parts, "  ")
}

// cell is a table cell: html is what is written, text is what its width is
// measured on.
type cell struct{ text, html string }

func text(s string) cell { return cell{s, html.EscapeString(s)} }

// alignColumns pads every column but the last to its widest cell.
func alignColumns(rows [][]cell) []string {
	var widths []int
	for _, row := range rows {
		for i, c := range row {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(c.text))
		}
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		var b strings.Builder
		for i, c := range row {
			b.WriteString(c.html)
			if i < len(row)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c.text)+2))
			}
		}
		out = append(out, b.String())
	}
	return out
}
