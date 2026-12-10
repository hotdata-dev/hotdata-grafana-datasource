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

// checkReadOnly returns an error if sql holds a statement that is not a read.
// Each statement (split on top-level semicolons) is checked by its first
// keyword, which may sit inside parentheses as in "(SELECT 1) UNION …". For
// WITH and EXPLAIN, the next statement keyword at the same depth is checked
// instead, so "WITH x AS (…) DELETE …" is refused.
func checkReadOnly(sql string) error {
	for _, stmt := range splitStatements(sql) {
		if len(stmt) == 0 {
			continue
		}
		first := stmt[0]
		kw := first.word
		if kw == "WITH" || kw == "EXPLAIN" {
			kw = ""
			for _, t := range stmt[1:] {
				if t.depth == first.depth && statementKeywords[t.word] {
					kw = t.word
					break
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
	}
	return nil
}

type token struct {
	word  string // upper-cased
	depth int    // parenthesis depth
}

// splitStatements tokenizes sql into statements of upper-cased words with
// their parenthesis depth. String literals, quoted identifiers and comments
// are skipped, so their contents never count as keywords.
func splitStatements(sql string) [][]token {
	var (
		stmts [][]token
		cur   []token
		depth int
	)
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		switch {
		case c == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			i += 2
			for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			i += 2
		case c == '\'' || c == '"' || c == '`':
			// A doubled quote inside the literal is an escaped quote.
			i++
			for i < n {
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
		case c == '$' && i+1 < n && (sql[i+1] == '$' || isWordStart(sql[i+1])):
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
