package mcpserver

import (
	"fmt"
	"regexp"
	"strings"
)

// This file decides which databases a read-only statement touches, so a key
// with a database allow-list cannot read outside it through run_select,
// run_saved_query, explain_query or estimate_query.
//
// It is a conservative lexical analysis, not a SQL parser, and it fails
// closed: anything it cannot classify with confidence is rejected. What it
// does NOT see through is ClickHouse objects that read other databases on
// their own: a view, Distributed, Merge or Dictionary-backed table living in
// an allowed database. The ClickHouse user's grants remain the real boundary
// for those.

type tokKind int

const (
	tkWord   tokKind = iota // bare identifier or keyword
	tkIdent                 // `quoted` or "quoted" identifier
	tkString                // 'string literal'
	tkNumber
	tkPunct
)

type token struct {
	kind tokKind
	text string // identifier text unquoted; punctuation as is
}

func (t token) is(word string) bool {
	return t.kind == tkWord && strings.EqualFold(t.text, word)
}

func (t token) punct(p string) bool { return t.kind == tkPunct && t.text == p }

// name reports whether t can name something: a bare or quoted identifier.
func (t token) name() bool { return t.kind == tkWord || t.kind == tkIdent }

// errUnclear is returned for input the analysis refuses to guess about.
type errUnclear struct{ why string }

func (e errUnclear) Error() string { return e.why }

// tokenizeSQL splits sql into tokens, dropping whitespace and comments. In
// strict mode, constructs whose meaning ClickHouse's lexer and this one could
// disagree on (nested block comments, # comments, $ heredocs, non-ASCII
// outside literals) are an error instead of a guess.
func tokenizeSQL(sql string, strict bool) ([]token, error) {
	var out []token
	i, n := 0, len(sql)
	unclear := func(why string) ([]token, error) {
		return nil, errUnclear{"could not analyze the query safely: " + why}
	}
	for i < n {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '-' && i+1 < n && sql[i+1] == '-':
			// Ending at \r too can only make more text count as SQL.
			for i < n && sql[i] != '\n' && sql[i] != '\r' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				if strict {
					return unclear("unterminated /* comment")
				}
				return out, nil
			}
			body := sql[i+2 : i+2+end]
			if strict && strings.Contains(body, "/*") {
				return unclear("nested /* comments")
			}
			i += 2 + end + 2
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			var sb strings.Builder
			closed := false
			for j < n {
				ch := sql[j]
				if ch == '\\' && j+1 < n {
					sb.WriteByte(sql[j+1])
					j += 2
					continue
				}
				if ch == c {
					if j+1 < n && sql[j+1] == c {
						sb.WriteByte(c)
						j += 2
						continue
					}
					closed = true
					j++
					break
				}
				sb.WriteByte(ch)
				j++
			}
			if !closed {
				if strict {
					return unclear("unterminated quote")
				}
				return out, nil
			}
			kind := tkIdent
			if c == '\'' {
				kind = tkString
			}
			out = append(out, token{kind: kind, text: sb.String()})
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < n && isIdentPart(sql[j]) {
				j++
			}
			out = append(out, token{kind: tkWord, text: sql[i:j]})
			i = j
		case c >= '0' && c <= '9':
			j := i + 1
			for j < n && (isIdentPart(sql[j]) || sql[j] == '.') {
				j++
			}
			out = append(out, token{kind: tkNumber, text: sql[i:j]})
			i = j
		case strict && (c == '#' || c == '$'):
			return unclear(fmt.Sprintf("%q outside a string literal", c))
		case strict && c >= 0x80:
			return unclear("non-ASCII character outside a string literal")
		default:
			out = append(out, token{kind: tkPunct, text: string(c)})
			i++
		}
	}
	return out, nil
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') }

// settingsClause reports whether sql carries its own SETTINGS clause
// (SETTINGS name = ...). With readonly=1 ClickHouse refuses it anyway, but the
// gateway's read-only-profile retry would drop CH-UI's own caps and try
// again, so it is rejected before reaching ClickHouse.
func settingsClause(sql string) bool {
	toks, _ := tokenizeSQL(sql, false)
	for i := 0; i+2 < len(toks); i++ {
		if toks[i].is("SETTINGS") && toks[i+1].name() && toks[i+2].punct("=") {
			return true
		}
	}
	return false
}

// tableRef is one table the statement reads. DB is empty for an unqualified
// name, which ClickHouse resolves against the session's current database.
type tableRef struct {
	DB, Table string
}

// safeTableFuncs generate data without reading any database or external
// source. Every other table function is refused for allow-listed keys.
var safeTableFuncs = map[string]bool{
	"numbers": true, "numbers_mt": true, "zeros": true, "zeros_mt": true,
	"generate_series": true, "generateseries": true, "values": true,
	"generaterandom": true, "null": true,
}

// harmlessSystemTables can be read by any key: they hold no data.
var harmlessSystemTables = map[string]bool{
	"one": true, "numbers": true, "numbers_mt": true, "zeros": true, "zeros_mt": true,
}

// dataByNameFuncs read a table or dictionary named in a string argument,
// which the lexical analysis cannot resolve.
var dataByNameFuncRe = regexp.MustCompile(`(?i)^(dict\w*|joinget\w*|hascolumnintable|getsubcolumn)$`)

// inFuncRe matches the function forms of the IN operator, whose second
// argument may name a table: in(x, db.t), globalNotIn(x, db.t).
var inFuncRe = regexp.MustCompile(`(?i)^(global)?(not)?(null)?in(ignoreset)?$`)

// wantsExpr are the words after which an expression or a name follows, so
// the next word is an identifier even when it is spelled like a keyword.
var wantsExpr = map[string]bool{
	"ON": true, "USING": true, "AND": true, "OR": true, "NOT": true, "XOR": true,
	"IN": true, "LIKE": true, "ILIKE": true, "REGEXP": true, "BETWEEN": true, "IS": true,
	"AS": true, "THEN": true, "ELSE": true, "WHEN": true, "CASE": true, "DIV": true,
	"MOD": true, "DISTINCT": true, "ALL": true, "ANY": true, "TIES": true, "GLOBAL": true,
	"SELECT": true, "WHERE": true, "PREWHERE": true, "HAVING": true, "QUALIFY": true,
	"BY": true, "LIMIT": true, "OFFSET": true, "FROM": true, "JOIN": true, "WITH": true,
	"INTERVAL": true, "ARRAY": true, "RECURSIVE": true, "OVER": true, "ESCAPE": true,
	"COLLATE": true, "EXISTS": true,
}

// endsExpr reports whether t can be the last token of an expression or a
// table name. A keyword can only follow such a token; after anything else the
// word is a name, and treating it as a keyword would misread the statement.
func (t token) endsExpr() bool {
	switch t.kind {
	case tkIdent, tkString, tkNumber:
		return true
	case tkWord:
		return !wantsExpr[strings.ToUpper(t.text)]
	}
	return t.punct(")") || t.punct("]") || t.punct("}")
}

// tableSuffix are words that can follow a table alias. A clause keyword
// before one of them is that alias, not a clause.
var tableSuffix = map[string]bool{
	"FINAL": true, "SAMPLE": true, "ON": true, "USING": true, "AS": true,
}

// steers reports whether the walk below acts on the word w.
func steers(w string) bool {
	switch w = strings.ToUpper(w); w {
	case "AS", "WITH", "FROM", "ARRAY", "JOIN", "IN", "ON", "USING", "OFFSET", "UNION", "INTERSECT", "EXCEPT":
		return true
	}
	return clauseWords[w]
}

// fromSyntaxFuncs take FROM as argument syntax, not as a table position:
// extract(YEAR FROM ts), substring(s FROM 1 FOR 2), trim(BOTH ' ' FROM s).
// FROM is not an operator, so skipping it can never hide a table; IN is an
// operator in these calls like anywhere else.
var fromSyntaxFuncs = map[string]bool{
	"extract": true, "substring": true, "substr": true, "trim": true, "ltrim": true,
	"rtrim": true, "overlay": true,
}

// clause keywords that end a FROM list at the same nesting level.
var clauseWords = map[string]bool{
	"WHERE": true, "PREWHERE": true, "GROUP": true, "HAVING": true, "ORDER": true,
	"LIMIT": true, "SETTINGS": true, "WINDOW": true, "QUALIFY": true, "FORMAT": true,
	"INTO": true, "SELECT": true, "INTERPOLATE": true, "FETCH": true,
}

type scope struct {
	parent *scope
	clause string          // last clause keyword seen at this level
	ctes   map[string]bool // WITH name AS (subquery) defined at this level
	// recursive is set inside WITH RECURSIVE.
	recursive bool
	// selected is set once this statement's SELECT was seen.
	selected bool
	// cte is the WITH name this level is the body of. It is registered when
	// the body ends, because a CTE does not see itself: the same name inside
	// the body is a real table.
	cte string
	// fn is the lower-cased function whose argument list this level is,
	// when FROM or IN can be argument syntax there (fromSyntaxFuncs, and
	// position); "" otherwise.
	fn string
	// args is set after a comma or the separator IN at this level: later
	// INs in position(...) are operators.
	args bool
}

// argSyntax reports whether the keyword kw at this level is function
// argument syntax rather than a table position.
func (s *scope) argSyntax(kw string) bool {
	switch kw {
	case "FROM":
		return fromSyntaxFuncs[s.fn]
	case "IN":
		// position(needle IN haystack): only the first IN, before any comma.
		return s.fn == "position" && !s.args
	}
	return false
}

func (s *scope) addCTE(name string) {
	if s.ctes == nil {
		s.ctes = map[string]bool{}
	}
	s.ctes[name] = true
}

func (s *scope) isCTE(name string) bool {
	for p := s; p != nil; p = p.parent {
		if p.ctes[name] {
			return true
		}
	}
	return false
}

func (s *scope) inFromList() bool {
	switch s.clause {
	case "FROM", "JOIN", "ON", "USING":
		return true
	}
	return false
}

// referencedTables lists the tables sql reads, failing closed. params are
// the query's bind values (param_<name>) so {t:Identifier} placeholders in
// table positions can be resolved. A nil error means every table position
// was understood; CTE references are left out because their bodies are
// scanned like any other subquery.
func referencedTables(sql string, params map[string]string) ([]tableRef, error) {
	toks, err := tokenizeSQL(sql, true)
	if err != nil {
		return nil, err
	}
	if len(toks) == 0 {
		return nil, errUnclear{"empty statement"}
	}
	if !(toks[0].is("SELECT") || toks[0].is("WITH") || toks[0].punct("(")) {
		return nil, errUnclear{"keys with a database allow-list can run SELECT / WITH statements only; use list_tables and describe_table to browse"}
	}

	var refs []tableRef
	cur := &scope{}
	at := func(i int) token {
		if i >= 0 && i < len(toks) {
			return toks[i]
		}
		return token{kind: tkPunct}
	}

	// skipParens returns the index of the first token from i on that is not "(".
	skipParens := func(i int) int {
		for at(i).punct("(") {
			i++
		}
		return i
	}
	queryAt := func(i int) bool {
		return at(i).is("SELECT") || at(i).is("WITH") || at(i).is("FROM")
	}

	// startsStatement reports whether a WITH at toks[i] can open a statement.
	startsStatement := func(i int) bool {
		p := at(i - 1)
		if p.is("ALL") || p.is("DISTINCT") {
			p = at(i - 2)
		}
		return i == 0 || p.punct("(") || p.is("UNION") || p.is("EXCEPT") || p.is("INTERSECT")
	}

	// keywordHere refuses a word that is spelled like a clause keyword but
	// may stand where a name does, inside a FROM list: reading it as the
	// clause would end the list early and hide the tables after it.
	keywordHere := func(i int, up string) error {
		next := at(i + 1)
		ok := at(i - 1).endsExpr()
		switch up {
		case "GROUP", "ORDER":
			ok = ok && next.is("BY")
		case "INTO":
			ok = ok && next.is("OUTFILE")
		case "FETCH":
			ok = ok && (next.is("FIRST") || next.is("NEXT"))
		case "WINDOW":
			ok = ok && next.name() && at(i+2).is("AS")
		case "SETTINGS":
			ok = ok && next.name() && at(i+2).punct("=")
		case "FORMAT":
			end := i+2 >= len(toks) || at(i+2).punct(")") || at(i+2).punct(";") || at(i+2).is("SETTINGS")
			ok = ok && next.name() && end
		case "INTERPOLATE":
			ok = false // only valid after ORDER BY
		case "UNION", "INTERSECT":
			ok = ok && (next.is("ALL") || next.is("DISTINCT") || next.punct("(") || queryAt(i+1))
		case "WITH":
			ok = ok && (next.is("TOTALS") || next.is("ROLLUP") || next.is("CUBE"))
		default: // WHERE, PREWHERE, HAVING, QUALIFY, LIMIT, SELECT
			switch {
			case next.kind == tkWord:
				ok = ok && !tableSuffix[strings.ToUpper(next.text)]
			case next.kind == tkPunct:
				ok = ok && (next.punct("(") || next.punct("[") || next.punct("{") || next.punct("-") || (up == "SELECT" && next.punct("*")))
			}
		}
		if !ok {
			return errUnclear{fmt.Sprintf("%q is used as a name inside FROM or JOIN; quote it with backticks", at(i).text)}
		}
		return nil
	}

	// partAt reads one name part at toks[i]: an identifier, or a
	// {name:Identifier} placeholder resolved from params. It returns the
	// text and how many tokens it spans (0 when toks[i] is neither).
	partAt := func(i int) (string, int, error) {
		t := at(i)
		if t.name() {
			return t.text, 1, nil
		}
		if !t.punct("{") {
			return "", 0, nil
		}
		if !(at(i+1).name() && at(i+2).punct(":") && at(i+3).is("Identifier") && at(i+4).punct("}")) {
			return "", 0, errUnclear{"a query parameter in a table position must be {name:Identifier}"}
		}
		v, ok := params["param_"+at(i+1).text]
		if !ok || !simpleIdentPathRe.MatchString(v) {
			return "", 0, errUnclear{fmt.Sprintf("parameter %q does not name a table as db.table or table", at(i+1).text)}
		}
		return v, 5, nil
	}

	// tableAt reads the table expression starting at toks[i] and returns the
	// index of its last token (i-1 when it consumed nothing).
	tableAt := func(i int, inList bool) (int, error) {
		t := at(i)
		if t.punct("(") {
			if !inList && !queryAt(skipParens(i)) {
				return 0, errUnclear{"only a subquery can stand in parentheses after FROM or JOIN"}
			}
			return i - 1, nil // subquery or tuple: scanned as the walk continues
		}
		if t.name() && at(i+1).punct("(") {
			fn := strings.ToLower(t.text)
			if inList && (fn == "tuple" || fn == "array") {
				return i - 1, nil
			}
			if t.kind == tkWord && safeTableFuncs[fn] {
				return i, nil
			}
			return 0, errUnclear{fmt.Sprintf("table function %s() is not allowed for keys with a database allow-list", t.text)}
		}
		var parts []string
		j := i
		for {
			text, width, err := partAt(j)
			if err != nil {
				return 0, err
			}
			if width == 0 {
				break
			}
			if width == 1 {
				parts = append(parts, text) // `a.b` is one name
			} else {
				parts = append(parts, strings.Split(text, ".")...)
			}
			j += width
			if !at(j).punct(".") {
				break
			}
			j++
		}
		if len(parts) == 0 {
			if inList {
				return i - 1, nil // IN 'literal', IN 1: not a table
			}
			return 0, errUnclear{fmt.Sprintf("could not tell which table %q refers to", t.text)}
		}
		if at(j-1).punct(".") || at(j).punct(".") {
			return 0, errUnclear{fmt.Sprintf("could not resolve %s.", strings.Join(parts, "."))}
		}
		switch len(parts) {
		case 1:
			if !cur.isCTE(parts[0]) {
				refs = append(refs, tableRef{Table: parts[0]})
			}
		case 2:
			refs = append(refs, tableRef{DB: parts[0], Table: parts[1]})
		default:
			return 0, errUnclear{fmt.Sprintf("could not resolve %s", strings.Join(parts, "."))}
		}
		return j - 1, nil
	}

	// inParens checks x IN (...) for names ClickHouse would read as a table:
	// IN (t) and IN (db.t) mean the same as IN db.t, and in a list the second
	// element could be the table of the function form in(x, db.t).
	inParens := func(open int) error {
		depth, first, start := 0, true, false
		for j := open; j < len(toks); j++ {
			switch {
			case at(j).punct("("):
				depth++
				start = depth == 1 || start
				continue
			case at(j).punct(")"):
				if depth--; depth == 0 {
					return nil
				}
			case at(j).punct(",") && depth == 1:
				start, first = true, false
				continue
			}
			if !start {
				continue
			}
			start = false
			t := at(j)
			param := t.punct("{") && at(j+3).is("Identifier")
			if !param && (!t.name() || t.is("NULL") || t.is("TRUE") || t.is("FALSE")) {
				continue
			}
			end := j + 1
			if param {
				end = j + 5
			}
			for at(end).punct(".") && at(end+1).name() {
				end += 2
			}
			if !at(end).punct(")") && !at(end).punct(",") && !at(end).is("AS") {
				continue // part of an expression or a subquery
			}
			if !first {
				return errUnclear{"a name in an IN (...) list may read a table; use literals or a subquery"}
			}
			if _, err := tableAt(j, true); err != nil {
				return err
			}
		}
		return nil // unbalanced: the walk reports it
	}

	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch t.kind {
		case tkPunct:
			switch t.text {
			case "(":
				fn := ""
				if p := strings.ToLower(at(i - 1).text); at(i-1).kind == tkWord && (fromSyntaxFuncs[p] || p == "position") {
					fn = p
				}
				cte := ""
				if cur.clause == "WITH" && at(i-1).is("AS") && at(i-2).name() && queryAt(skipParens(i)) &&
					(at(i-3).is("WITH") || at(i-3).is("RECURSIVE") || at(i-3).punct(",")) {
					cte = at(i - 2).text
				}
				cur = &scope{parent: cur, fn: fn, cte: cte}
			case ")":
				if cur.parent == nil {
					return nil, errUnclear{"unbalanced parentheses"}
				}
				cte := cur.cte
				cur = cur.parent
				if cte != "" {
					cur.addCTE(cte)
				}
			case ",":
				cur.args = true
				if cur.fn == "" && cur.inFromList() {
					next, err := tableAt(i+1, false)
					if err != nil {
						return nil, err
					}
					i = next
				}
			}
			continue
		case tkWord, tkIdent:
		default:
			continue
		}

		// Function calls that read a table or dictionary named in a string.
		if at(i+1).punct("(") && dataByNameFuncRe.MatchString(t.text) {
			return nil, errUnclear{fmt.Sprintf("%s() reads data by name and is not allowed for keys with a database allow-list", t.text)}
		}
		if at(i+1).punct("(") && !at(i-1).punct(".") && inFuncRe.MatchString(t.text) {
			// x IN (...) and x GLOBAL NOT IN (...) are operators.
			j := i - 1
			for at(j).is("NOT") || at(j).is("GLOBAL") {
				j--
			}
			if !t.is("IN") || !(at(j).endsExpr() || cur.argSyntax("IN")) {
				return nil, errUnclear{fmt.Sprintf("%s() may read a table; write it as x IN (...)", t.text)}
			}
		}
		if at(i - 1).punct(".") {
			continue // the second half of a.b is never a keyword
		}
		// WITH db.t AS x: an identifier aliased in WITH may name a table.
		if cur.clause == "WITH" && (at(i-1).is("WITH") || at(i-1).punct(",")) {
			parts := []string{t.text}
			j := i + 1
			for ; at(j).punct(".") && at(j+1).name(); j += 2 {
				parts = append(parts, at(j+1).text)
			}
			if at(j).is("AS") && !at(j+1).punct("(") {
				switch {
				case len(parts) == 1 && !cur.isCTE(parts[0]):
					refs = append(refs, tableRef{Table: parts[0]})
				case len(parts) == 2:
					refs = append(refs, tableRef{DB: parts[0], Table: parts[1]})
				case len(parts) > 2:
					return nil, errUnclear{fmt.Sprintf("could not resolve %s", strings.Join(parts, "."))}
				}
			}
		}
		if t.kind != tkWord {
			continue
		}
		up := strings.ToUpper(t.text)
		if up == "SELECT" {
			cur.fn = "" // a statement here is not function argument syntax
		}
		switch up {
		case "AS":
			next := at(i + 1)
			if next.punct("(") {
				continue // name AS (subquery): handled at the parenthesis
			}
			if next.name() {
				if next.kind == tkWord && steers(next.text) && !at(i-1).endsExpr() {
					return nil, errUnclear{`"as" may be used as a name; quote it with backticks`}
				}
				i++ // an alias, whatever word it is
			}
		case "WITH":
			if cur.inFromList() {
				if err := keywordHere(i, up); err != nil {
					return nil, err
				}
			}
			switch strings.ToUpper(at(i + 1).text) {
			case "TOTALS", "FILL", "TIES", "ROLLUP", "CUBE":
			default:
				if !startsStatement(i) {
					return nil, errUnclear{`"with" is used as a name; quote it with backticks`}
				}
				cur.clause = "WITH"
				cur.recursive = at(i + 1).is("RECURSIVE")
			}
		case "FROM":
			if cur.argSyntax("FROM") {
				continue
			}
			// a IS [NOT] DISTINCT FROM b is a comparison.
			// IS can also be a column with the alias "distinct", so an
			// operand must stand before it. SELECT TOP 5 and
			// SELECT DISTINCT ON (x) end like an operand but are not one.
			if at(i - 1).is("DISTINCT") {
				is := i - 2
				if at(is).is("NOT") {
					is--
				}
				if operand := at(is - 1); at(is).is("IS") && operand.endsExpr() {
					if cur.clause == "SELECT" && (operand.kind == tkNumber || operand.punct(")")) {
						return nil, errUnclear{"IS DISTINCT FROM is ambiguous here; put the comparison in parentheses or use <=>"}
					}
					continue
				}
			}
			cur.clause = "FROM"
			next, err := tableAt(i+1, false)
			if err != nil {
				return nil, err
			}
			i = next
		case "JOIN":
			if at(i-1).is("ARRAY") && at(i-2).endsExpr() {
				cur.clause = "ARRAY JOIN"
				continue
			}
			cur.clause = "JOIN"
			next, err := tableAt(i+1, false)
			if err != nil {
				return nil, err
			}
			i = next
		case "IN":
			if cur.argSyntax("IN") {
				cur.args = true
				continue
			}
			if at(i + 1).punct("(") {
				if err := inParens(i + 1); err != nil {
					return nil, err
				}
				continue
			}
			next, err := tableAt(i+1, true)
			if err != nil {
				return nil, err
			}
			i = next
		case "ON", "USING":
			if cur.inFromList() {
				cur.clause = up
			}
		case "OFFSET":
			// SAMPLE k OFFSET m stays inside the FROM list.
			if !cur.inFromList() {
				cur.clause = up
			}
		case "UNION", "INTERSECT":
			if cur.clause == "WITH" {
				return nil, errUnclear{fmt.Sprintf("%q is used as a name; quote it with backticks", t.text)}
			}
			if cur.inFromList() {
				if err := keywordHere(i, up); err != nil {
					return nil, err
				}
			}
			cur.clause, cur.ctes, cur.selected = "", nil, false
			// Only the branches after the first one see a recursive CTE.
			if cur.cte != "" && cur.parent.recursive {
				cur.parent.addCTE(cur.cte)
			}
		case "EXCEPT":
			// set operator, not the * EXCEPT (col) column modifier
			if n := at(i + 1); n.is("SELECT") || n.is("WITH") || n.is("ALL") || n.is("DISTINCT") || (n.punct("(") && (at(i+2).is("SELECT") || at(i+2).is("WITH") || at(i+2).punct("("))) {
				cur.clause, cur.ctes, cur.selected = "", nil, false
			}
		default:
			// format(...) is a function, FORMAT a clause.
			if clauseWords[up] && !(up == "FORMAT" && at(i+1).punct("(")) {
				if cur.clause == "WITH" && up != "SELECT" || up == "SELECT" && cur.selected {
					return nil, errUnclear{fmt.Sprintf("%q is used as a name; quote it with backticks", t.text)}
				}
				if cur.inFromList() {
					if err := keywordHere(i, up); err != nil {
						return nil, err
					}
				}
				if up == "SELECT" {
					cur.selected = true
				}
				cur.clause = up
			}
		}
	}
	if cur.parent != nil {
		return nil, errUnclear{"unbalanced parentheses"}
	}
	return refs, nil
}

var simpleIdentPathRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// checkAllowedDatabases rejects sql when the key has a database allow-list
// and the statement reads, or might read, a database outside it. Keys
// without an allow-list are not checked.
func checkAllowedDatabases(lookupCurrentDB func() (string, error), k allowList, sql string, params map[string]string) error {
	set := k.set()
	if set == nil {
		return nil
	}
	refs, err := referencedTables(sql, params)
	if err != nil {
		return fmt.Errorf("query rejected: %v (this key is limited to databases: %s)", err, k.describe())
	}
	var current string
	for _, r := range refs {
		db := r.DB
		if db == "" {
			if current == "" {
				if current, err = lookupCurrentDB(); err != nil || current == "" {
					return fmt.Errorf("query rejected: could not determine the current database for unqualified table %q; qualify it as database.table", r.Table)
				}
			}
			db = current
		}
		if set[db] {
			continue
		}
		if strings.EqualFold(db, "system") && harmlessSystemTables[strings.ToLower(r.Table)] {
			continue
		}
		return fmt.Errorf("query rejected: database %q (table %s) is not in this key's allowlist; allowed: %s", db, r.Table, k.describe())
	}
	return nil
}

// allowList adapts the key's comma-separated AllowedDatabases.
type allowList string

func (a allowList) set() map[string]bool {
	raw := strings.TrimSpace(string(a))
	if raw == "" {
		return nil
	}
	set := make(map[string]bool)
	for _, d := range strings.Split(raw, ",") {
		if d = strings.TrimSpace(d); d != "" {
			set[d] = true
		}
	}
	return set
}

func (a allowList) describe() string {
	var names []string
	for _, d := range strings.Split(string(a), ",") {
		if d = strings.TrimSpace(d); d != "" {
			names = append(names, d)
		}
	}
	return strings.Join(names, ", ")
}
