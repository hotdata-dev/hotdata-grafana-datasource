package plugin

import (
	"fmt"
	"strings"
)

// The Hotdata query API accepts writes (INSERT, UPDATE, DELETE, CREATE TABLE,
// DROP TABLE) when the API key has write permission. A dashboard panel or
// alert rule must never change data, so the plugin refuses any statement that
// is not a read before it reaches the API.

// readKeywords are the statement keywords that only read data.
var readKeywords = map[string]bool{
	"SELECT":   true,
	"VALUES":   true,
	"SHOW":     true,
	"DESCRIBE": true,
	"DESC":     true,
	"TABLE":    true,
}

// statementKeywords are the words that can start the main body of a statement,
// read or write. After WITH or EXPLAIN, the first of these at the top level
// decides what the statement does.
var statementKeywords = map[string]bool{
	"SELECT": true, "VALUES": true, "TABLE": true,
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true,
	"CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true,
	"COPY": true, "REPLACE": true, "UPSERT": true,
}

// writeKeywords are the statement keywords that change data. After WITH or
// EXPLAIN, one at any depth refuses the statement, so a data-modifying CTE
// such as "WITH d AS (DELETE … RETURNING *) SELECT …" is refused too.
var writeKeywords = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true,
	"CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true,
	"COPY": true, "UPSERT": true,
}

// lexMode is one reading of the SQL's lexical rules. Dialects disagree: a
// backslash escapes a quote in ClickHouse and Postgres E'…' strings but not
// in standard SQL; $$…$$ is a string in Postgres only; # starts a comment in
// ClickHouse and // in Snowflake; Postgres and DuckDB nest /* */ comments.
// The plugin cannot know which reading the server uses, so checkReadOnly
// scans with every combination and refuses if any of them finds a write.
// Refusing too much is the safe direction.
type lexMode struct {
	backslashEscapes bool
	dollarQuotes     bool
	hashComments     bool
	slashComments    bool
	nestedComments   bool
}

// lexModes holds every combination of the lexMode flags.
var lexModes = func() []lexMode {
	const flags = 5
	modes := make([]lexMode, 0, 1<<flags)
	for bits := 0; bits < 1<<flags; bits++ {
		modes = append(modes, lexMode{
			backslashEscapes: bits&1 != 0,
			dollarQuotes:     bits&2 != 0,
			hashComments:     bits&4 != 0,
			slashComments:    bits&8 != 0,
			nestedComments:   bits&16 != 0,
		})
	}
	return modes
}()

// checkReadOnly returns an error if sql holds a statement that is not a read
// under any lexical mode.
func checkReadOnly(sql string) error {
	for _, m := range lexModes {
		if err := checkStatements(splitStatements(sql, m)); err != nil {
			return err
		}
	}
	return nil
}

// checkStatements checks each statement (split on top-level semicolons) by
// its first keyword, which may sit inside parentheses as in
// "(SELECT 1) UNION …". For WITH and EXPLAIN, any write keyword refuses the
// statement; otherwise the next statement keyword at the same depth is
// checked, so "WITH x AS (…) DELETE …" is refused.
func checkStatements(stmts [][]token) error {
	for _, stmt := range stmts {
		if len(stmt) == 0 {
			continue
		}
		first := stmt[0]
		kw := first.word
		if kw == "WITH" || kw == "EXPLAIN" {
			kw = ""
			for _, t := range stmt[1:] {
				if writeKeywords[t.word] {
					kw = t.word
					break
				}
				if kw == "" && t.depth == first.depth && statementKeywords[t.word] {
					kw = t.word
				}
			}
			if kw == "" {
				// Nothing recognizable follows; let the server parse it.
				continue
			}
		}
		if !readKeywords[kw] {
			return fmt.Errorf("only read queries are allowed: %s statements are refused by the Hotdata datasource", kw)
		}
		// SELECT … INTO t creates table t in Postgres and DataFusion.
		for _, t := range stmt {
			if t.word == "INTO" && t.depth == first.depth {
				return fmt.Errorf("only read queries are allowed: SELECT … INTO statements are refused by the Hotdata datasource")
			}
		}
	}
	return nil
}

type token struct {
	word  string // upper-cased
	depth int    // parenthesis depth
}

// splitStatements tokenizes sql into statements of upper-cased words with
// their parenthesis depth, reading it with the lexical rules in m. String
// literals, quoted identifiers and comments are skipped, so their contents
// never count as keywords.
func splitStatements(sql string, m lexMode) [][]token {
	var (
		stmts [][]token
		cur   []token
		depth int
	)
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		switch {
		case c == '-' && i+1 < n && sql[i+1] == '-',
			c == '#' && m.hashComments,
			c == '/' && i+1 < n && sql[i+1] == '/' && m.slashComments:
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			// In nested mode, each /* opens a level and the comment ends when
			// its */ closes the outermost one.
			i += 2
			level := 1
			for i+1 < n {
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					if level--; level == 0 {
						break
					}
					continue
				}
				if m.nestedComments && sql[i] == '/' && sql[i+1] == '*' {
					level++
					i += 2
					continue
				}
				i++
			}
			if level > 0 {
				i = n
			}
		case c == '\'' || c == '"' || c == '`':
			// A doubled quote inside the literal is an escaped quote, and in
			// backslash mode so is \'.
			i++
			for i < n {
				if m.backslashEscapes && sql[i] == '\\' {
					i += 2
					continue
				}
				if sql[i] == c {
					if i+1 < n && sql[i+1] == c {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
		case m.dollarQuotes && c == '$' && i+1 < n && (sql[i+1] == '$' || isWordStart(sql[i+1])):
			// Postgres dollar-quoted string: $$…$$ or $tag$…$tag$. A $name
			// without a closing $ is a parameter, left as a plain word.
			j := i + 1
			for j < n && isWordChar(sql[j]) {
				j++
			}
			if j < n && sql[j] == '$' {
				tag := sql[i : j+1]
				if end := strings.Index(sql[j+1:], tag); end >= 0 {
					i = j + 1 + end + len(tag)
				} else {
					i = n
				}
			} else {
				i = j
			}
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case c == ';' && depth == 0:
			stmts = append(stmts, cur)
			cur = nil
			i++
		case isWordStart(c):
			j := i
			for j < n && isWordChar(sql[j]) {
				j++
			}
			cur = append(cur, token{word: strings.ToUpper(sql[i:j]), depth: depth})
			i = j
		default:
			i++
		}
	}
	return append(stmts, cur)
}

func isWordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isWordChar(c byte) bool {
	return isWordStart(c) || (c >= '0' && c <= '9')
}
