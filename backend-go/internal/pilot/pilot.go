package pilot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrDenied   = errors.New("private pilot admission denied")
	ErrConflict = errors.New("pilot operation id is already bound")
	ErrStorage  = errors.New("private pilot storage unavailable")
	ErrLookup   = errors.New("pilot settlement observation unavailable")
)

const MaxParticipants = 3

type SessionKind string

const PrivateAccount SessionKind = "private_account"

type Actor struct {
	ID   string
	Kind SessionKind
}

type Policy struct {
	Enabled                     bool
	Participants, Approvers     []string
	Network, USDCMint, FeeAsset string
	MaxUSDC, BudgetUSDC         int64
	MaxFee                      int64
}

type Transfer struct {
	Network, USDCMint, FeeAsset string
	Source, Destination         string
	USDC, MaxFee                int64
}

type Intent struct {
	ID        string
	Account   string
	Transfer  Transfer
	ExpiresAt time.Time
}

type State string

const (
	Approved  State = "approved"
	Unknown   State = "unknown"
	Pending   State = "pending"
	Confirmed State = "confirmed"
	Failed    State = "failed"
)

type Record struct {
	Intent
	State State
}

type Observation struct {
	State    State
	ProofRef string
}

type Observer interface {
	Observe(context.Context, Intent) (Observation, error)
}

type Store struct {
	db        *sql.DB
	operators []string
}

const applicationID = 0x4f50494c

func Open(ctx context.Context, path string, operators []string) (*Store, error) {
	if !filepath.IsAbs(path) || filepath.Ext(path) != ".sqlite" {
		return nil, ErrStorage
	}
	if !validIDs(operators) {
		return nil, ErrDenied
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		if file.Close() != nil {
			return nil, ErrStorage
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, ErrStorage
	}
	dsn := (&url.URL{Scheme: "file", Path: filepath.Clean(path), RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, ErrStorage
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, operators: slices.Clone(operators)}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		var id, tables int
		if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
			return err
		}
		if id == applicationID {
			return nil
		}
		if id != 0 {
			return ErrStorage
		}
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&tables); err != nil {
			return err
		}
		if tables != 0 {
			return ErrStorage
		}
		_, err := tx.ExecContext(ctx, `
			PRAGMA application_id = 1330661708;
			CREATE TABLE policies (
				revision INTEGER PRIMARY KEY, actor TEXT NOT NULL,
				policy TEXT NOT NULL, at INTEGER NOT NULL
			);
			CREATE TABLE operations (
				id TEXT PRIMARY KEY, account TEXT NOT NULL, transfer TEXT NOT NULL,
				expires_at INTEGER NOT NULL,
				revision INTEGER NOT NULL, usdc INTEGER NOT NULL,
				state TEXT NOT NULL CHECK (state IN ('approved','unknown','pending','confirmed','failed'))
			);
			CREATE TABLE events (
				seq INTEGER PRIMARY KEY, operation_id TEXT NOT NULL, actor TEXT NOT NULL,
				state TEXT NOT NULL, proof_ref TEXT NOT NULL, at INTEGER NOT NULL
			);
		`)
		return err
	}); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) SetPolicy(ctx context.Context, operator Actor, p Policy) error {
	if !allowed(operator, s.operators) {
		return ErrDenied
	}
	if !p.Enabled {
		p = Policy{}
	} else if !validIDs(p.Participants) || !validIDs(p.Approvers) ||
		len(p.Participants) == 0 || len(p.Participants) > MaxParticipants || len(p.Approvers) == 0 ||
		!validIDs([]string{p.Network, p.USDCMint, p.FeeAsset}) || p.USDCMint == p.FeeAsset ||
		p.MaxUSDC <= 0 || p.BudgetUSDC < p.MaxUSDC || p.MaxFee <= 0 {
		return ErrDenied
	}
	data, _ := json.Marshal(p)
	return s.write(ctx, func(tx *sql.Tx) error {
		var network, mint, fee string
		err := tx.QueryRowContext(ctx, `
			SELECT json_extract(policy, '$.Network'), json_extract(policy, '$.USDCMint'), json_extract(policy, '$.FeeAsset')
			FROM policies WHERE json_extract(policy, '$.Enabled') = 1 ORDER BY revision LIMIT 1
		`).Scan(&network, &mint, &fee)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if p.Enabled && err == nil && (network != p.Network || mint != p.USDCMint || fee != p.FeeAsset) {
			return ErrDenied
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO policies(actor, policy, at) VALUES (?, ?, ?)", operator.ID, string(data), time.Now().UnixNano())
		return err
	})
}

func (s *Store) Approve(ctx context.Context, human Actor, in Intent) error {
	if human.ID == in.Account || !validIDs([]string{in.ID, in.Account, in.Transfer.Source, in.Transfer.Destination}) ||
		in.Transfer.Source == in.Transfer.Destination {
		return ErrDenied
	}
	expires := in.ExpiresAt.Unix()
	data, _ := json.Marshal(in.Transfer)
	return s.write(ctx, func(tx *sql.Tx) error {
		p, revision, err := currentPolicy(ctx, tx)
		if err != nil {
			return err
		}
		now := time.Now()
		if !p.permits(Actor{in.Account, PrivateAccount}, in.Transfer) ||
			!allowed(human, p.Approvers) || expires <= now.Unix() ||
			expires > now.Add(15*time.Minute).Unix() || in.ExpiresAt.Nanosecond() != 0 {
			return ErrDenied
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO operations(id, account, transfer, expires_at, revision, usdc, state)
			VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING
		`, in.ID, in.Account, string(data), expires, revision, in.Transfer.USDC, Approved)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return event(ctx, tx, in.ID, human.ID, Approved, "")
	})
}

func (s *Store) Begin(ctx context.Context, account Actor, in Intent) (Record, bool, error) {
	if account.Kind != PrivateAccount || account.ID != in.Account {
		return Record{}, false, ErrDenied
	}
	var result Record
	var claimed bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		p, revision, err := currentPolicy(ctx, tx)
		if err != nil {
			return err
		}
		if !p.Enabled || !allowed(account, p.Participants) {
			return ErrDenied
		}
		var stored storedRecord
		err = stored.scan(tx.QueryRowContext(ctx, selectOperation+" WHERE id = ? AND account = ?", in.ID, account.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if stored.Transfer != in.Transfer || !stored.ExpiresAt.Equal(in.ExpiresAt) {
			return ErrConflict
		}
		if stored.State != Approved {
			result = stored.Record
			return nil
		}
		if !p.permits(account, in.Transfer) || revision != stored.revision || !time.Now().Before(stored.ExpiresAt) {
			return ErrDenied
		}
		var reserved int64
		err = tx.QueryRowContext(ctx, "SELECT coalesce(sum(usdc), 0) FROM operations WHERE state IN ('unknown','pending','confirmed')").Scan(&reserved)
		if err != nil {
			return err
		}
		if reserved > p.BudgetUSDC-in.Transfer.USDC {
			return ErrDenied
		}
		if _, err := tx.ExecContext(ctx, "UPDATE operations SET state = ? WHERE id = ?", Unknown, in.ID); err != nil {
			return err
		}
		stored.State = Unknown
		result, claimed = stored.Record, true
		return event(ctx, tx, in.ID, account.ID, Unknown, "")
	})
	if err != nil {
		return Record{}, false, err
	}
	return result, claimed, nil
}

func (s *Store) Unsettled(ctx context.Context) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, selectOperation+" WHERE state IN ('unknown','pending') ORDER BY id")
	if err != nil {
		return nil, ErrStorage
	}
	defer rows.Close()
	var records []Record
	for rows.Next() {
		var r storedRecord
		if err := r.scan(rows); err != nil {
			return nil, ErrStorage
		}
		records = append(records, r.Record)
	}
	if rows.Err() != nil {
		return nil, ErrStorage
	}
	return records, nil
}

func (s *Store) Reconcile(ctx context.Context, id string, observer Observer) error {
	if observer == nil {
		return ErrLookup
	}
	var r storedRecord
	err := r.scan(s.db.QueryRowContext(ctx, selectOperation+" WHERE id = ? AND state IN ('unknown','pending')", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return ErrStorage
	}
	o, err := observer.Observe(ctx, r.Intent)
	if err != nil {
		return ErrLookup
	}
	switch o.State {
	case Unknown:
		return nil
	case Pending:
		if o.ProofRef != "" {
			return ErrLookup
		}
	case Confirmed, Failed:
		if !validIDs([]string{o.ProofRef}) {
			return ErrLookup
		}
	default:
		return ErrLookup
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE operations SET state = ? WHERE id = ?
			AND (state = 'unknown' OR (state = 'pending' AND ? IN ('confirmed','failed')))
		`, o.State, id, o.State)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		return event(ctx, tx, id, "", o.State, o.ProofRef)
	})
}

func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStorage
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		if errors.Is(err, ErrDenied) || errors.Is(err, ErrConflict) {
			return err
		}
		return ErrStorage
	}
	if tx.Commit() != nil {
		return ErrStorage
	}
	return nil
}

func currentPolicy(ctx context.Context, tx *sql.Tx) (Policy, int64, error) {
	var data string
	var revision int64
	err := tx.QueryRowContext(ctx, "SELECT revision, policy FROM policies ORDER BY revision DESC LIMIT 1").Scan(&revision, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return Policy{}, 0, ErrDenied
	}
	if err != nil {
		return Policy{}, 0, err
	}
	var p Policy
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		return Policy{}, 0, err
	}
	return p, revision, nil
}

func (p Policy) permits(a Actor, tr Transfer) bool {
	return p.Enabled && allowed(a, p.Participants) && tr.Network == p.Network &&
		tr.USDCMint == p.USDCMint && tr.FeeAsset == p.FeeAsset &&
		tr.USDC > 0 && tr.USDC <= p.MaxUSDC && tr.MaxFee > 0 && tr.MaxFee <= p.MaxFee
}

func allowed(a Actor, ids []string) bool {
	return a.Kind == PrivateAccount && slices.Contains(ids, a.ID)
}

func validIDs(ids []string) bool {
	for _, id := range ids {
		if len(id) == 0 || len(id) > 128 || strings.IndexFunc(id, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
		}) >= 0 {
			return false
		}
	}
	return true
}

const selectOperation = "SELECT id, account, transfer, expires_at, state, revision FROM operations"

type storedRecord struct {
	Record
	revision int64
}

func (r *storedRecord) scan(row interface{ Scan(...any) error }) error {
	var data string
	var expires int64
	if err := row.Scan(&r.ID, &r.Account, &data, &expires, &r.State, &r.revision); err != nil {
		return err
	}
	r.ExpiresAt = time.Unix(expires, 0).UTC()
	return json.Unmarshal([]byte(data), &r.Transfer)
}

func event(ctx context.Context, tx *sql.Tx, id, actor string, state State, proofRef string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO events(operation_id, actor, state, proof_ref, at) VALUES (?, ?, ?, ?, ?)", id, actor, state, proofRef, time.Now().UnixNano())
	return err
}
