package cmd

import (
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func init() {
	var (
		useSQLite  bool
		useMySQL   bool
		format     string
		asJSON     bool
		allowWrite bool
		ssh        sshFlags
	)

	cmd := &cobra.Command{
		Use:   "query <sql>",
		Short: "Run an ad-hoc SQL query against videos.db (default) or WordPress MySQL (--mysql)",
		Long: `Runs one SQL statement against the local SQLite tracking DB (--sqlite, the default)
or the WordPress MySQL/MariaDB database (--mysql, optionally through --tunnel).

Read-only statements (SELECT, WITH ... SELECT, SHOW, EXPLAIN, DESCRIBE, PRAGMA key)
are always allowed. Writes against videos.db require --allow-write; writes against
MySQL are always refused.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sqlText := strings.TrimSpace(args[0])
			if sqlText == "" {
				return fmt.Errorf("empty SQL query")
			}
			if useSQLite && useMySQL {
				return fmt.Errorf("--sqlite and --mysql are mutually exclusive")
			}
			if asJSON {
				format = "json"
			}
			switch format {
			case "table", "csv", "json":
			default:
				return fmt.Errorf("invalid --format %q (want table, csv, or json)", format)
			}
			readOnly := isReadOnlyQuery(sqlText)
			if !readOnly && useMySQL {
				return fmt.Errorf("refusing to run a write statement against MySQL; query is read-only there")
			}
			if !readOnly && !allowWrite {
				return fmt.Errorf("refusing to run a write statement against %s without --allow-write", cfg.DBPath)
			}

			var db *sql.DB
			if useMySQL {
				ms, err := ssh.open()
				if err != nil {
					return err
				}
				defer ms.Close()
				db = ms.DB()
			} else {
				st, err := openStore()
				if err != nil {
					return err
				}
				defer st.Close()
				db = st.DB()
			}

			if !readOnly {
				res, err := db.ExecContext(cmd.Context(), sqlText)
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				fmt.Fprintf(cmd.OutOrStdout(), "OK (%d rows affected)\n", n)
				return nil
			}

			rows, err := db.QueryContext(cmd.Context(), sqlText)
			if err != nil {
				return err
			}
			defer rows.Close()
			cols, err := rows.Columns()
			if err != nil {
				return err
			}
			return writeQueryRows(cmd, rows, cols, format)
		},
	}

	f := cmd.Flags()
	f.BoolVar(&useSQLite, "sqlite", false, "Query the local SQLite tracking DB (default)")
	f.BoolVar(&useMySQL, "mysql", false, "Query WordPress MySQL/MariaDB instead of videos.db (read-only)")
	f.StringVar(&format, "format", "table", "Output format: table, csv, or json")
	f.BoolVar(&asJSON, "json", false, "Shorthand for --format json")
	f.BoolVar(&allowWrite, "allow-write", false, "Allow INSERT/UPDATE/DELETE/DDL against videos.db")
	ssh.register(cmd)

	rootCmd.AddCommand(cmd)
}

func scanQueryRow(rows *sql.Rows, n int) ([]any, error) {
	vals := make([]any, n)
	ptrs := make([]any, n)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	for i, v := range vals {
		if b, ok := v.([]byte); ok {
			vals[i] = string(b)
		}
	}
	return vals, nil
}

func queryCell(v any) string {
	if v == nil {
		return "NULL"
	}
	return fmt.Sprint(v)
}

func writeQueryRows(cmd *cobra.Command, rows *sql.Rows, cols []string, format string) error {
	out := cmd.OutOrStdout()
	switch format {
	case "json":
		list := []map[string]any{}
		for rows.Next() {
			vals, err := scanQueryRow(rows, len(cols))
			if err != nil {
				return err
			}
			obj := make(map[string]any, len(cols))
			for i, c := range cols {
				obj[c] = vals[i]
			}
			list = append(list, obj)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	case "csv":
		w := csv.NewWriter(out)
		if err := w.Write(cols); err != nil {
			return err
		}
		for rows.Next() {
			vals, err := scanQueryRow(rows, len(cols))
			if err != nil {
				return err
			}
			rec := make([]string, len(vals))
			for i, v := range vals {
				if v != nil {
					rec[i] = fmt.Sprint(v)
				}
			}
			if err := w.Write(rec); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		w.Flush()
		return w.Error()
	default:
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, strings.Join(cols, "\t"))
		for rows.Next() {
			vals, err := scanQueryRow(rows, len(cols))
			if err != nil {
				return err
			}
			strs := make([]string, len(vals))
			for i, v := range vals {
				strs[i] = queryCell(v)
			}
			fmt.Fprintln(tw, strings.Join(strs, "\t"))
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return tw.Flush()
	}
}

// isReadOnlyQuery classifies SQL statements for choosing QueryContext vs ExecContext.
// Strips leading whitespace and SQL comments (-- and /* ... */), treats PRAGMA assignments
// (containing '=') and CTE writes (WITH ... INSERT/UPDATE/DELETE/REPLACE) as writes.
func isReadOnlyQuery(sqlText string) bool {
	s := stripLeadingSQLComments(sqlText)
	if s == "" {
		return false
	}

	kw, rest := firstSQLKeyword(s)
	switch kw {
	case "SELECT", "SHOW", "EXPLAIN", "DESCRIBE", "DESC", "VALUES":
		return true
	case "PRAGMA":
		// PRAGMA key = val is a mutating directive; PRAGMA key or PRAGMA fn(...) is read-only.
		return !strings.Contains(rest, "=")
	case "WITH":
		return !cteHasTopLevelWrite(s)
	default:
		return false
	}
}

func stripLeadingSQLComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			if nl := strings.IndexByte(s, '\n'); nl >= 0 {
				s = s[nl+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(s, "/*") {
			if end := strings.Index(s[2:], "*/"); end >= 0 {
				s = s[2+end+2:]
				continue
			}
			return ""
		}
		return s
	}
}

func firstSQLKeyword(s string) (kw, rest string) {
	i := 0
	for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || s[i] == '_') {
		i++
	}
	return strings.ToUpper(s[:i]), strings.TrimSpace(s[i:])
}

// cteHasTopLevelWrite scans a WITH statement at parenthesis depth 0 (skipping comments and
// string literals) and returns true if its main statement verb is INSERT/UPDATE/DELETE/REPLACE.
func cteHasTopLevelWrite(s string) bool {
	depth := 0
	inSingle := false
	inDouble := false
	i := 0
	for i < len(s) {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i += 2
					continue
				}
				inDouble = false
			}
			i++
			continue
		}
		if ch == '-' && i+1 < len(s) && s[i+1] == '-' {
			if nl := strings.IndexByte(s[i:], '\n'); nl >= 0 {
				i += nl + 1
				continue
			}
			return false
		}
		if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
			if end := strings.Index(s[i+2:], "*/"); end >= 0 {
				i += 2 + end + 2
				continue
			}
			return false
		}
		switch ch {
		case '\'':
			inSingle = true
			i++
		case '"':
			inDouble = true
			i++
		case '(':
			depth++
			i++
		case ')':
			if depth > 0 {
				depth--
			}
			i++
		default:
			if depth == 0 && ((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
				start := i
				for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || s[i] == '_') {
					i++
				}
				word := strings.ToUpper(s[start:i])
				switch word {
				case "INSERT", "UPDATE", "DELETE", "REPLACE":
					return true
				case "SELECT":
					return false
				}
			} else {
				i++
			}
		}
	}
	return false
}
