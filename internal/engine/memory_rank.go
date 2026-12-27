// memory_rank.go — how a memory search picks and orders documents.
//
// The index (constellation FTS5) answers three questions about a plain query,
// and the answers are merged:
//
//   - strict: which documents contain every word that carries meaning. Words
//     such as "how", "do" and "the" are not required: a question used to miss
//     the one document about its subject because that document never says
//     "when".
//   - loose: which documents contain some of those words. Without it, one
//     misspelt or extra word made the whole search empty.
//   - phrase and title: documents that hold the words side by side, or have
//     them in the title, fetched on their own so a long list of strong body
//     matches cannot push them out of the candidate set.
//
// The order is bm25 over the meaningful words, raised for a title match, for
// having every word and for having them side by side, then multiplied by a
// fixed weight for the kind of source (memorySourceWeight).
//
// Two rules from earlier faults hold (myrgic/cogos#575, #578). Every result
// matched the index: a query none of whose words occur returns nothing. And
// nothing here is independent of the query: the source weight is a bounded
// factor on a relevance score, not a salience term added to it.
//
// A query that uses quotes or OR is the caller's own expression. It is never
// loosened, only ordered.
package engine

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	// memoryCandidates bounds what each question may contribute.
	memoryCandidates = 300

	// memoryBM25 weights the FTS columns: id (unindexed), title, content,
	// tags, sector, type.
	memoryBM25 = "bm25(documents_fts, 0, 8, 1, 3, 0.5, 0.5)"

	// Bonuses on a bm25 score scaled to 0..1.
	memoryBoostTitle  = 1.0 // every meaningful word is in the title
	memoryBoostExact  = 0.5 // and the title says little else
	memoryBoostStrict = 0.5 // the document has every meaningful word
	memoryBoostPhrase = 1.0 // and has them side by side
	memoryBoostMax    = 1 + memoryBoostTitle + memoryBoostExact + memoryBoostStrict + memoryBoostPhrase

	// memoryPartialFloor drops a document that has only some of the words
	// when it scores below this share of the best hit.
	memoryPartialFloor = 0.4

	memoryMatchAll     = "all"
	memoryMatchPartial = "partial"

	// Highlight marks for matched title words. Control characters, so a
	// title cannot contain them by accident.
	memoryMarkOpen, memoryMarkClose = "\x02", "\x03"
)

// memorySearchOpts narrows a search. MemDirs are directories under .cog/mem
// ("semantic/research/"); a document must be in one of them.
type memorySearchOpts struct {
	Limit    int
	Sector   string
	MemDirs  []string
	Excerpts bool
}

// weighSources: within research notes alone the kind of source says nothing.
func (o memorySearchOpts) weighSources() bool {
	return !slices.Equal(o.MemDirs, stageResearchDirs)
}

// memoryDoc is one ranked document.
type memoryDoc struct {
	rowid   int64
	Path    string
	Title   string
	Score   float64 // 0..1, comparable within one search only
	Match   string  // memoryMatchAll or memoryMatchPartial
	Excerpt string
	bm25    float64
}

// memoryStopwords are left out of what a plain query requires.
var memoryStopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a about an and any are as at be been but by can could did do does
		for from get got had has have how i if in into is it its me my of on or our should so some that
		the their them then there these they this those to us was we were what when where which who whom
		why will with would you your
		don't what's it's how's where's who's that's i'm we're didn't doesn't isn't`) {
		m[w] = true
	}
	return m
}()

// memoryWord matches one word as the unicode61 tokenizer sees it, closely
// enough to count title words.
var memoryWord = regexp.MustCompile(`[\pL\pN]+`)

// memoryQueryPlan is a query as FTS5 MATCH expressions. An empty one is not
// asked. words is how many index words the terms hold.
type memoryQueryPlan struct {
	strict, loose, phrase, title string
	terms                        string // any term: used to mark titles and cut excerpts
	fallback                     string // the parts of a compound term, asked only when all else is empty
	words                        int
}

func ftsQuote(s string) string { return `"` + s + `"` }

func planMemoryQuery(raw string) memoryQueryPlan {
	toks := trimDanglingFTSOperators(tokenizeFTSQuery(raw))
	explicit := false
	var words []string // bare words in order
	for _, t := range toks {
		if t.op || t.phrase {
			explicit = true
		}
		words = append(words, t.text)
	}
	if strict := buildFTSQuery(raw); explicit || len(toks) < 2 {
		p := memoryQueryPlan{strict: strings.TrimSpace(strict), terms: strings.TrimSpace(strict)}
		p.words = len(memoryDistinctWords(strings.Join(words, " ")))
		if !explicit {
			p.fallback = memoryCompoundParts(words)
		}
		return p
	}

	// The words that carry meaning, and the span of the query they cover.
	var terms []string
	seen := map[string]bool{}
	first, last := -1, -1
	for i, w := range words {
		bare := strings.ToLower(strings.TrimFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }))
		if bare == "" || memoryStopwords[strings.ReplaceAll(bare, "’", "'")] {
			continue
		}
		if first < 0 {
			first = i
		}
		last = i
		if !seen[bare] {
			seen[bare] = true
			terms = append(terms, ftsQuote(w))
		}
	}
	if len(terms) == 0 {
		// Only stopwords or punctuation: ask for exactly that.
		q := buildFTSQuery(raw)
		return memoryQueryPlan{strict: q, terms: q, words: len(memoryDistinctWords(raw))}
	}
	p := memoryQueryPlan{
		strict:   strings.Join(terms, " AND "),
		terms:    strings.Join(terms, " OR "),
		fallback: memoryCompoundParts(words),
		words:    len(memoryDistinctWords(strings.Join(terms, " "))),
	}
	if len(terms) > 1 {
		p.loose = p.terms
		p.phrase = ftsQuote(strings.Join(words[first:last+1], " "))
		p.title = "{title} : (" + p.strict + ")"
	}
	return p
}

// memoryCompoundParts splits compound terms ("stage-tunnel-failover",
// "serve_compat.go") into their words, for a query that matched nothing. Parts
// that are short or have digits are left out: looking for "0" and "31" would
// answer a missing version number with noise.
func memoryCompoundParts(words []string) string {
	var parts []string
	seen := map[string]bool{}
	for _, w := range words {
		sub := memoryWord.FindAllString(strings.ToLower(w), -1)
		if len(sub) < 2 {
			continue
		}
		for _, s := range sub {
			if len([]rune(s)) < 3 || seen[s] || memoryStopwords[s] || strings.ContainsFunc(s, unicode.IsNumber) {
				continue
			}
			seen[s] = true
			parts = append(parts, ftsQuote(s))
		}
	}
	return strings.Join(parts, " OR ")
}

func memoryDistinctWords(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range memoryWord.FindAllString(strings.ToLower(s), -1) {
		m[w] = true
	}
	return m
}

// memorySourceWeight ranks what someone wrote to keep above what was
// collected by the bulk. Agent session records quote whole task prompts and
// arXiv notes number in the tens of thousands, so on bm25 alone they fill the
// top of most searches. The factor is bounded: a clearly better match from
// any source still comes first.
func memorySourceWeight(path string) float64 {
	p := filepath.ToSlash(path)
	switch {
	case !strings.HasSuffix(strings.ToLower(p), ".md"):
		return 0.4 // an event-log line, not a document
	case strings.Contains(p, "/.cog/mem/semantic/observations/conversations/"):
		return 0.6
	case strings.Contains(p, "/.cog/mem/semantic/observations/"):
		return 0.75
	case strings.Contains(p, "/.cog/mem/semantic/inbox/"):
		return 0.8
	}
	return 1
}

// rankMemory answers a search from the index. It returns an error when the
// index did not answer, and no documents when nothing matched.
func rankMemory(db *sql.DB, query string, opts memorySearchOpts) ([]memoryDoc, error) {
	if opts.Limit <= 0 {
		return nil, nil
	}
	// FTS5 ends its query at a NUL byte, inside a quoted term too.
	plan := planMemoryQuery(strings.ReplaceAll(query, "\x00", " "))
	if plan.strict == "" {
		return nil, nil // nothing searchable in the query
	}

	docs := map[int64]*memoryDoc{}
	collect := func(match string) (map[int64]bool, error) {
		found := map[int64]bool{}
		if match == "" {
			return found, nil
		}
		hits, err := memoryCandidateRows(db, match, opts)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			found[h.rowid] = true
			docs[h.rowid] = h
		}
		return found, nil
	}
	if _, err := collect(plan.loose); err != nil {
		return nil, err
	}
	if _, err := collect(plan.strict); err != nil {
		return nil, err
	}
	phrase, err := collect(plan.phrase)
	if err != nil {
		return nil, err
	}
	if _, err := collect(plan.title); err != nil {
		return nil, err
	}
	if len(docs) == 0 && plan.fallback != "" {
		plan.terms, plan.words = plan.fallback, len(memoryDistinctWords(plan.fallback))
		if _, err := collect(plan.fallback); err != nil {
			return nil, err
		}
	}
	if len(docs) == 0 {
		return nil, nil
	}

	ids := make([]int64, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	// bm25 of different questions is on different scales, so every candidate
	// is scored again by the same one: any of the terms.
	best := 0.0
	if err := memoryAux(db, memoryBM25, plan.terms, ids, func(id int64, s string) {
		// bm25() is negative, and more negative is better.
		if rank, err := strconv.ParseFloat(s, 64); err == nil {
			docs[id].bm25 = math.Abs(rank)
			best = math.Max(best, docs[id].bm25)
		}
	}); err != nil {
		return nil, err
	}
	// The strict window is cut like the others, so ask again about exactly
	// these documents.
	strict := map[int64]bool{}
	if err := memoryAux(db, `rowid`, plan.strict, ids, func(id int64, _ string) { strict[id] = true }); err != nil {
		return nil, err
	}
	titles := map[int64]string{}
	mark := fmt.Sprintf(`highlight(documents_fts, 1, char(%d), char(%d))`, memoryMarkOpen[0], memoryMarkClose[0])
	if err := memoryAux(db, mark, plan.terms, ids, func(id int64, s string) { titles[id] = s }); err != nil {
		return nil, err
	}

	ranked := make([]memoryDoc, 0, len(docs))
	for id, d := range docs {
		inTitle := float64(len(memoryMarkedWords(titles[id])))
		cover := math.Min(1, inTitle/math.Max(1, float64(plan.words)))
		filled := math.Min(1, inTitle/math.Max(1, float64(len(memoryDistinctWords(d.Title)))))
		boost := 1 + memoryBoostTitle*cover*cover + memoryBoostExact*cover*filled
		d.Match = memoryMatchPartial
		if strict[id] {
			d.Match = memoryMatchAll
			boost += memoryBoostStrict
		}
		if phrase[id] {
			boost += memoryBoostPhrase
		}
		rel := 1.0
		if best > 0 {
			rel = d.bm25 / best
		}
		d.Score = rel * boost / memoryBoostMax
		if opts.weighSources() {
			d.Score *= memorySourceWeight(d.Path)
		}
		ranked = append(ranked, *d)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Score != ranked[j].Score {
			return ranked[i].Score > ranked[j].Score
		}
		return ranked[i].Path < ranked[j].Path
	})

	out := make([]memoryDoc, 0, min(opts.Limit, len(ranked)))
	for _, d := range ranked {
		if len(out) == opts.Limit {
			break
		}
		if d.Match == memoryMatchPartial && d.Score < memoryPartialFloor*ranked[0].Score {
			continue
		}
		out = append(out, d)
	}
	if opts.Excerpts {
		at := map[int64]int{}
		ids = ids[:0]
		for i, d := range out {
			at[d.rowid] = i
			ids = append(ids, d.rowid)
		}
		if err := memoryAux(db, `snippet(documents_fts, 2, '', '', '…', 40)`, plan.terms, ids, func(id int64, s string) {
			out[at[id]].Excerpt = strings.Join(strings.Fields(s), " ")
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// memoryCandidateRows asks the index one question.
func memoryCandidateRows(db *sql.DB, match string, opts memorySearchOpts) ([]*memoryDoc, error) {
	where := `documents_fts MATCH ? AND COALESCE(d.status, '') != 'deprecated'`
	args := []any{match}
	if opts.Sector != "" {
		where += ` AND d.sector = ?`
		args = append(args, opts.Sector)
	}
	if len(opts.MemDirs) > 0 {
		var in []string
		for _, dir := range opts.MemDirs {
			in = append(in, `instr(d.path, ?) > 0`)
			args = append(args, "/.cog/mem/"+dir)
		}
		where += ` AND (` + strings.Join(in, " OR ") + `)`
	}
	args = append(args, max(memoryCandidates, opts.Limit))
	rows, err := db.Query(`
		SELECT f.rowid, d.path, d.title
		FROM documents_fts f
		JOIN documents d ON d.id = f.id
		WHERE `+where+`
		ORDER BY `+memoryBM25+`, d.path
		LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("fts query: %w", err)
	}
	defer rows.Close()
	var out []*memoryDoc
	for rows.Next() {
		var d memoryDoc
		if err := rows.Scan(&d.rowid, &d.Path, &d.Title); err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		out = append(out, &d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rows: %w", err)
	}
	return out, nil
}

// memoryAux evaluates one FTS5 expression for the given documents that match.
// The + keeps SQLite from looking the documents up one by one: bm25() would then
// weigh the terms over the whole index again for each of them.
func memoryAux(db *sql.DB, expr, match string, ids []int64, each func(id int64, value string)) error {
	if len(ids) == 0 {
		return nil
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+1)
	args = append(args, match)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := db.Query(`SELECT rowid, `+expr+` FROM documents_fts WHERE documents_fts MATCH ? AND +rowid IN (`+in+`)`, args...)
	if err != nil {
		return fmt.Errorf("fts query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var v sql.NullString
		if err := rows.Scan(&id, &v); err != nil {
			return fmt.Errorf("scan row: %w", err)
		}
		each(id, v.String)
	}
	return rows.Err()
}

// memoryMarkedWords is the distinct words highlight() marked in a title.
func memoryMarkedWords(marked string) map[string]bool {
	m := map[string]bool{}
	for {
		_, rest, ok := strings.Cut(marked, memoryMarkOpen)
		if !ok {
			return m
		}
		var in string
		in, marked, ok = strings.Cut(rest, memoryMarkClose)
		if !ok {
			return m
		}
		for w := range memoryDistinctWords(in) {
			m[w] = true
		}
	}
}
