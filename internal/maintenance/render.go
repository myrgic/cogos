package maintenance

import (
	"fmt"
	"strings"
	"time"
)

// Render writes the set as instructions to an agent, or "" when there is
// nothing declared. The text can outlive the moment it was written (it stays
// in a transcript), so it gives absolute times and tells the reader to check
// its own clock as well as saying how things stand now.
func Render(set Set, now time.Time) string {
	if len(set.Windows) == 0 && len(set.Problems) == 0 {
		return ""
	}
	groups := map[State][]Window{}
	for _, w := range set.Windows {
		s := w.StateAt(now)
		groups[s] = append(groups[s], w)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "## Maintenance Windows\n\nAs of %s. Compare `ends` with the current time before relying on a window, and again before each action.\n",
		now.UTC().Format(time.RFC3339))

	for _, w := range groups[StateActive] {
		fmt.Fprintf(&sb, "\n### ACTIVE: %s (%s)\n", w.Name, w.Scope)
		fmt.Fprintf(&sb, "- Ends %s (%s left). At or after that time this window grants nothing.\n",
			w.Ends.Format(time.RFC3339), left(w.Ends.Sub(now)))
		fmt.Fprintf(&sb, "- Covers only %s. If you can't tell whether a target is covered, it isn't: ask.\n", covers(w))
		fmt.Fprintf(&sb, "- Allowed without asking: %s\n", strings.Join(w.Allows, "; "))
		if len(w.StillAsk) > 0 {
			fmt.Fprintf(&sb, "- Still ask first: %s\n", strings.Join(w.StillAsk, "; "))
		}
		if w.Conduct != "" {
			fmt.Fprintf(&sb, "- How: %s\n", w.Conduct)
		}
		if w.Reason != "" {
			fmt.Fprintf(&sb, "- Why: %s\n", w.Reason)
		}
		fmt.Fprintf(&sb, "- Declared by %s\n", w.DeclaredBy)
	}
	if len(groups[StateActive]) > 1 {
		sb.WriteString("\nWhere two active windows cover the same target, anything either one says to ask about still needs asking.\n")
	}
	for _, w := range groups[StateStale] {
		fmt.Fprintf(&sb, "\n### STALE, CLEAN UP: %s (%s)\n", w.Name, w.Scope)
		fmt.Fprintf(&sb, "- Ended %s. It grants nothing: go back to asking.\n", w.Ends.Format(time.RFC3339))
		fmt.Fprintf(&sb, "- Tell the person it has ended and is due for cleanup: `cogos maintenance clear %s`\n", w.Name)
	}
	for _, p := range set.Problems {
		fmt.Fprintf(&sb, "\n### UNREADABLE: %s\n- It grants nothing until fixed. Tell the person: %s\n",
			oneLine(p.File), oneLine(p.Err))
	}
	for _, w := range groups[StateScheduled] {
		fmt.Fprintf(&sb, "\n### SCHEDULED: %s (%s)\n- Grants nothing until %s.\n",
			w.Name, w.Scope, w.Starts.Format(time.RFC3339))
	}
	return sb.String()
}

func covers(w Window) string {
	if len(w.Members) > 0 {
		return fmt.Sprintf("these members of %s: %s", w.Scope, strings.Join(w.Members, ", "))
	}
	return fmt.Sprintf("what belongs to %s", w.Scope)
}

func left(d time.Duration) string {
	if d < time.Minute {
		return "under 1m"
	}
	d = d.Truncate(time.Minute)
	days, h, m := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60
	if days > 0 {
		return fmt.Sprintf("%dd%dh", days, h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxText {
		s = s[:maxText]
	}
	return s
}
