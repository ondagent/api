package onda

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
)

// The Go port keeps one schema and one set of queries. SQLite stays the
// default engine; PostgreSQL is opt-in through the same code paths, and this
// file holds everything that has to know which engine is underneath:
//
//   - statement rewriting (? -> $n, rowid -> seq, INSERT OR IGNORE -> ON
//     CONFLICT DO NOTHING) so the query text in the feature files stays
//     SQLite-shaped;
//   - dialect checks for the couple of places where the two engines cannot
//     share a statement (the plan schema, table introspection, the monthly
//     ledger rollup);
//   - Row/Tx helpers whose behaviour depends on the engine.
//
// See docs/POSTGRES-REHEARSAL.md for what this covers and what it does not.

const (
	DialectSQLite   = "sqlite"
	DialectPostgres = "postgres"
)

// auditLockKey serializes appends to the audit hash chain across processes.
// PostgreSQL only: SQLite already has a single writer.
const auditLockKey int64 = 7429113

// Dialect reports the storage engine behind the handle ("" means SQLite).
func (db *DB) Dialect() string {
	if db.dialect == DialectPostgres {
		return DialectPostgres
	}
	return DialectSQLite
}

func (db *DB) isPostgres() bool { return db.dialect == DialectPostgres }

// rewriteSQL translates a SQLite-shaped statement for PostgreSQL. It is a
// no-op for SQLite and for statements that need nothing.
func rewriteSQL(dialect, query string) string {
	if dialect != DialectPostgres {
		return query
	}
	out := pgRewriteLiterals(query)
	if strings.Contains(out, "INSERT OR IGNORE INTO") {
		out = strings.ReplaceAll(out, "INSERT OR IGNORE INTO", "INSERT INTO")
		out += " ON CONFLICT DO NOTHING"
	}
	return out
}

// pgRewriteLiterals rebinds ? to $n and renames the rowid pseudo-column, never
// touching text inside single-quoted literals.
func pgRewriteLiterals(query string) string {
	var b strings.Builder
	b.Grow(len(query) + 16)
	n := 0
	inStr := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if inStr {
			b.WriteByte(ch)
			if ch == '\'' {
				if i+1 < len(query) && query[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				inStr = false
			}
			continue
		}
		switch {
		case ch == '\'':
			inStr = true
			b.WriteByte(ch)
		case ch == '?':
			n++
			b.WriteString("$")
			b.WriteString(strconv.Itoa(n))
		case wordAt(query, i, "rowid"):
			b.WriteString("seq")
			i += len("rowid") - 1
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// wordAt reports whether query has the bare word kw at i. A leading dot is a
// qualifier (e.rowid is rowid), so it does not block the match; every other
// identifier character does, which keeps order_id and rowids out.
func wordAt(query string, i int, kw string) bool {
	if !strings.HasPrefix(query[i:], kw) {
		return false
	}
	if i > 0 && isIdentByte(query[i-1]) && query[i-1] != '.' {
		return false
	}
	if end := i + len(kw); end < len(query) && isIdentByte(query[end]) {
		return false
	}
	return true
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '.' ||
		(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// Query, QueryRow, Exec and Begin shadow the embedded *sql.DB methods so every
// statement in the application passes through rewriteSQL exactly once.
func (db *DB) Query(query string, args ...any) (*sql.Rows, error) {
	return db.DB.Query(rewriteSQL(db.dialect, query), args...)
}

func (db *DB) QueryRow(query string, args ...any) *sql.Row {
	return db.DB.QueryRow(rewriteSQL(db.dialect, query), args...)
}

func (db *DB) Exec(query string, args ...any) (sql.Result, error) {
	return db.DB.Exec(rewriteSQL(db.dialect, query), args...)
}

func (db *DB) Begin() (*Tx, error) {
	return db.BeginTx(context.Background(), nil)
}

func (db *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	tx, err := db.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Tx{db: db, tx: tx}, nil
}

// Tx is the transaction handle used application-wide. It rewrites statements
// the same way DB does and exposes the row helpers the SQLite path relies on.
type Tx struct {
	db *DB
	tx *sql.Tx
}

func (t *Tx) Query(query string, args ...any) (*sql.Rows, error) {
	return t.tx.Query(rewriteSQL(t.db.dialect, query), args...)
}

func (t *Tx) QueryRow(query string, args ...any) *sql.Row {
	return t.tx.QueryRow(rewriteSQL(t.db.dialect, query), args...)
}

func (t *Tx) Exec(query string, args ...any) (sql.Result, error) {
	return t.tx.Exec(rewriteSQL(t.db.dialect, query), args...)
}

func (t *Tx) Commit() error   { return t.tx.Commit() }
func (t *Tx) Rollback() error { return t.tx.Rollback() }

// GetRow mirrors DB.GetRow inside a transaction.
func (t *Tx) GetRow(query string, args ...any) *Row {
	rows, err := t.Query(query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	if !rows.Next() {
		return nil
	}
	vals := make([]any, len(cols))
	ptr := make([]any, len(cols))
	for i := range vals {
		ptr[i] = &vals[i]
	}
	if err := rows.Scan(ptr...); err != nil {
		return nil
	}
	return makeRow(cols, vals)
}

// insertID runs an INSERT that auto-generates an INTEGER id and returns it.
// SQLite reports it through LastInsertId; PostgreSQL needs RETURNING.
func (t *Tx) insertID(query string, args ...any) (int64, error) {
	if t.db.isPostgres() {
		var id int64
		if err := t.QueryRow(query+" RETURNING id", args...).Scan(&id); err != nil {
			return 0, err
		}
		return id, nil
	}
	res, err := t.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// tableCols lists a table's columns. PRAGMA is SQLite-only, so PostgreSQL asks
// information_schema instead.
func (db *DB) tableCols(table string) (map[string]bool, error) {
	if db.isPostgres() {
		rows, err := db.Query("SELECT column_name FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=?", table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err == nil {
				out[n] = true
			}
		}
		return out, rows.Err()
	}
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err == nil {
			out[name] = true
		}
	}
	return out, nil
}

// auditRecord builds the body hash and the exact JSON payload stored for one
// audit row. Both engines must produce identical bytes.
func auditRecord(prev string, confirmationID, userID *string, event string, payload any, created string) (string, string) {
	var cid, uid any
	if confirmationID != nil {
		cid = *confirmationID
	}
	if userID != nil {
		uid = *userID
	}
	body := MarshalJS(O(F("confirmationId", cid), F("userId", uid), F("event", event), F("payload", orEmptyObj(payload)), F("created", created)))
	return HashRecord(prev, string(body)), string(MarshalJS(orEmptyObj(payload)))
}
