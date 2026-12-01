package writepathaudit

// golden.go — the line-insensitive view the golden-diff gate matches on.
//
// The golden pins WHAT writes exist and WHERE: file, enclosing function,
// primitive, pattern, category, subsystem, raw expression. It deliberately
// does NOT pin source line/column numbers: every unrelated edit above a
// write site shifts them, which used to fail CI on pure line drift and force
// a regenerate-and-push round trip. Lines stay in the markdown report for
// human navigation, but are stripped before any comparison.
//
// A new write site, a removed one, a changed pattern, or a write moved to a
// different function or file all still change the view and still fail.

import (
	"regexp"
	"sort"
	"strings"
)

// GoldenView returns a copy of r with all line/column information removed
// and sites in a canonical order independent of their position in a file.
// The input is not modified.
func GoldenView(r *Report) *Report {
	out := *r
	out.Sites = make([]Site, len(r.Sites))
	copy(out.Sites, r.Sites)
	for i := range out.Sites {
		out.Sites[i].Line, out.Sites[i].Column = 0, 0
		out.Sites[i].Func = stripFuncLiteralLine(out.Sites[i].Func)
	}
	sort.SliceStable(out.Sites, func(i, j int) bool {
		a, b := out.Sites[i], out.Sites[j]
		switch {
		case a.File != b.File:
			return a.File < b.File
		case a.Func != b.Func:
			return a.Func < b.Func
		case a.Primitive != b.Primitive:
			return a.Primitive < b.Primitive
		case a.Pattern != b.Pattern:
			return a.Pattern < b.Pattern
		case a.Category != b.Category:
			return a.Category < b.Category
		}
		return a.Raw < b.Raw
	})
	out.Subprocess = make([]SubprocessSite, len(r.Subprocess))
	copy(out.Subprocess, r.Subprocess)
	for i := range out.Subprocess {
		out.Subprocess[i].Line, out.Subprocess[i].Column = 0, 0
		out.Subprocess[i].Func = stripFuncLiteralLine(out.Subprocess[i].Func)
	}
	sort.SliceStable(out.Subprocess, func(i, j int) bool {
		a, b := out.Subprocess[i], out.Subprocess[j]
		switch {
		case a.File != b.File:
			return a.File < b.File
		case a.Func != b.Func:
			return a.Func < b.Func
		}
		return a.Raw < b.Raw
	})
	return &out
}

var mdFileLine = regexp.MustCompile(`(\.go):\d+`)

// funcLiteralLine matches the source line that audit.go embeds in the label
// of an anonymous function ("func literal (line 432)"). The line is position,
// not identity: it moves whenever code above the literal moves, so the golden
// keeps only "func literal". Two literals in one file that hold the same write
// then compare as the same site twice, which the sorted multiset still counts.
var funcLiteralLine = regexp.MustCompile(`func literal \(line \d+\)`)

func stripFuncLiteralLine(label string) string {
	return funcLiteralLine.ReplaceAllString(label, "func literal")
}

// NormalizeMarkdown strips ":<line>" from every file:line reference and sorts
// each contiguous block of table rows, so two renderings of the same
// inventory that differ only in line numbers compare equal. Section
// headings, prose and block membership are untouched, so a row moving to a
// different section still differs.
func NormalizeMarkdown(md string) string {
	lines := strings.Split(funcLiteralLine.ReplaceAllString(mdFileLine.ReplaceAllString(md, "$1"), "func literal"), "\n")
	for i := 0; i < len(lines); {
		if !strings.HasPrefix(lines[i], "|") {
			i++
			continue
		}
		j := i
		for j < len(lines) && strings.HasPrefix(lines[j], "|") {
			j++
		}
		sort.Strings(lines[i:j])
		i = j
	}
	return strings.Join(lines, "\n")
}
