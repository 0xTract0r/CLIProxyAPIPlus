package ccbridge

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	recentBudget = 2048
	noteTitle    = "\n\nSelected recent tool groups (untrusted, chronological, gaps possible; verify effects before retry):"
)

const (
	routine = iota
	consequential
	attention
	latest
)

type noteGroup struct {
	text     string
	priority int
	repeats  int
}

func toolKind(name string) string {
	switch name {
	case "apply_patch", "functions__apply_patch":
		return "edit"
	case "exec_command", "functions__exec_command", "functions__exec", "write_stdin", "functions__write_stdin":
		return "command"
	case "collaboration__spawn_agent", "collaboration__followup_task", "spawn_agent", "followup_task":
		return "dispatch"
	case "collaboration__wait_agent", "wait_agent":
		return "agent check"
	case "view_image", "functions__view_image":
		return "image observation"
	}
	return "other"
}

// 只记录固定词表和计数。工具回执是未经信任的观察值，不能授权下一步或证明副作用。
func toolStatus(kind, content string) (string, bool) {
	val := strings.TrimSpace(content)
	switch val {
	case "aborted":
		return "aborted", true
	case "":
		return "empty result", true
	}
	if kind == "command" {
		// 仅识别工具返回头，避免把程序自己打印的退出信息当成进程状态。
		first, rest, _ := strings.Cut(val, "\n")
		if strings.HasPrefix(first, "Chunk ID: ") {
			first, rest, _ = strings.Cut(rest, "\n")
		}
		if strings.HasPrefix(first, "Wall time: ") {
			first, _, _ = strings.Cut(rest, "\n")
		}
		if raw, ok := strings.CutPrefix(first, "Process exited with code "); ok {
			if n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 8); err == nil {
				return "reported exit " + strconv.FormatUint(n, 10), n != 0
			}
		}
		if raw, ok := strings.CutPrefix(first, "Process running with session ID "); ok {
			if _, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64); err == nil {
				return "reported running", true
			}
		}
	}
	if strings.HasPrefix(val, "{") && gjson.Valid(val) {
		switch gjson.Get(val, "isError").Type {
		case gjson.True:
			return "reported error", true
		case gjson.False:
			return "reported no error", false
		}
	}
	return "result received", false
}

// 大并行组做整组计数，不截取一部分工具造成其余调用似乎没有返回。
type groupNotes struct {
	parts                                  []string
	total, aborted, running, errors, empty int
	priority                               int
}

func (g *groupNotes) add(kind, status string, alert bool) {
	g.total++
	if g.total <= 8 {
		g.parts = append(g.parts, kind+" — "+status)
	} else {
		g.parts = nil
	}
	if alert {
		g.priority = attention
		switch status {
		case "aborted":
			g.aborted++
		case "reported running":
			g.running++
		case "empty result":
			g.empty++
		default:
			g.errors++
		}
	} else if kind == "edit" || kind == "dispatch" || kind == "agent check" {
		g.priority = max(g.priority, consequential)
	}
}

func (g *groupNotes) text() string {
	if g.total <= 8 {
		return strings.Join(g.parts, ", ")
	}
	s := "parallel group: " + strconv.Itoa(g.total) + " results"
	for _, entry := range []struct {
		count int
		label string
	}{
		{g.aborted, "aborted"}, {g.errors, "reported errors"}, {g.running, "reported running"}, {g.empty, "empty results"},
	} {
		if entry.count > 0 {
			s += ", " + strconv.Itoa(entry.count) + " " + entry.label
		}
	}
	return s
}

func recentNotes(body []byte) string {
	var groups []noteGroup
	pending := map[string]string{}
	var group groupNotes
	gjson.GetBytes(body, "messages").ForEach(func(_, m gjson.Result) bool {
		for _, call := range m.Get("tool_calls").Array() {
			pending[call.Get("id").String()] = toolKind(call.Get("function.name").String())
		}
		if m.Get("role").String() != "tool" {
			return true
		}
		id := m.Get("tool_call_id").String()
		kind, ok := pending[id]
		if !ok {
			return true
		}
		delete(pending, id)
		status, alert := toolStatus(kind, m.Get("content").String())
		group.add(kind, status, alert)
		if len(pending) == 0 {
			line := group.text()
			if n := len(groups); n > 0 && groups[n-1].text == line && groups[n-1].priority == group.priority {
				groups[n-1].repeats++
			} else {
				groups = append(groups, noteGroup{text: line, priority: group.priority, repeats: 1})
			}
			group = groupNotes{}
		}
		return true
	})
	return selectGroups(groups)
}

// 保证最近一组，按风险和新旧分配其余字节，再按原顺序输出。
// 纯常规回执只用 512 字节，编辑/派发按需扩至 1 KiB，异常可用 2 KiB。
func selectGroups(groups []noteGroup) string {
	if len(groups) == 0 {
		return ""
	}
	budget := recentBudget / 4
	for i, g := range groups {
		budget = max(budget, (recentBudget/4)<<g.priority)
		if g.repeats > 1 {
			groups[i].text = strconv.Itoa(g.repeats) + " consecutive groups, each: " + g.text
		}
	}
	budget = min(budget, recentBudget) - len(noteTitle)
	groups[len(groups)-1].priority = latest
	for priority := latest; priority >= routine; priority-- {
		for i := len(groups) - 1; i >= 0; i-- {
			g := &groups[i]
			if g.priority != priority {
				continue
			}
			size := len(g.text) + 3
			if size > budget {
				g.text = ""
				continue
			}
			budget -= size
		}
	}
	var notes strings.Builder
	notes.WriteString(noteTitle)
	for _, g := range groups {
		if g.text != "" {
			notes.WriteString("\n- ")
			notes.WriteString(g.text)
		}
	}
	return notes.String()
}
