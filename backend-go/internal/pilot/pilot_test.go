package pilot

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var (
	operator = Actor{"operator", PrivateAccount}
	human    = Actor{"reviewer", PrivateAccount}
	member   = Actor{"member", PrivateAccount}
	limits   = Policy{
		Enabled: true, Participants: []string{member.ID}, Approvers: []string{human.ID},
		Network: "test-network", USDCMint: "test-mint", FeeAsset: "test-native",
		MaxUSDC: 60, BudgetUSDC: 100, MaxFee: 8,
	}
)

func setup(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pilot.sqlite")
	return openTestStore(t, path), path
}

func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(t.Context(), path, []string{operator.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func intent(id string) Intent {
	return Intent{
		ID: id, Account: member.ID, ExpiresAt: time.Now().Add(time.Minute).Truncate(time.Second),
		Transfer: Transfer{
			Network: limits.Network, USDCMint: limits.USDCMint, FeeAsset: limits.FeeAsset,
			Source: "test-source", Destination: "test-destination", USDC: 60, MaxFee: 8,
		},
	}
}

func requireErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func TestAdmissionFailsClosed(t *testing.T) {
	s, _ := setup(t)
	ctx := t.Context()
	in := intent("intent")
	requireErr(t, s.Approve(ctx, human, in), ErrDenied)
	_, claimed, err := s.Begin(ctx, member, in)
	requireErr(t, err, ErrDenied)
	if claimed {
		t.Fatal("claimed with zero configuration")
	}

	invalid := limits
	invalid.MaxUSDC = 0
	requireErr(t, s.SetPolicy(ctx, operator, invalid), ErrDenied)
	requireErr(t, s.SetPolicy(ctx, Actor{operator.ID, "demo"}, limits), ErrDenied)
	crowd := limits
	crowd.Participants = []string{"a", "b", "c", "d"}
	requireErr(t, s.SetPolicy(ctx, operator, crowd), ErrDenied)
	requireErr(t, s.SetPolicy(ctx, operator, limits), nil)
	_, _, err = s.Begin(ctx, member, in)
	requireErr(t, err, ErrDenied)

	for _, actor := range []Actor{{human.ID, "demo"}, {human.ID, ""}, {"outsider", PrivateAccount}, member} {
		requireErr(t, s.Approve(ctx, actor, in), ErrDenied)
	}
	for _, edit := range []func(*Intent){
		func(i *Intent) { i.Account = "outsider" },
		func(i *Intent) { i.ExpiresAt = time.Now().Add(-time.Minute).Truncate(time.Second) },
		func(i *Intent) { i.Transfer.USDC++ },
		func(i *Intent) { i.Transfer.MaxFee++ },
		func(i *Intent) { i.Transfer.Network = "other-network" },
		func(i *Intent) { i.Transfer.USDCMint = "other-mint" },
	} {
		changed := in
		edit(&changed)
		requireErr(t, s.Approve(ctx, human, changed), ErrDenied)
	}
	requireErr(t, s.Approve(ctx, human, in), nil)
	requireErr(t, s.Approve(ctx, human, in), ErrConflict)
	for _, actor := range []Actor{{member.ID, "demo"}, {member.ID, ""}, {"outsider", PrivateAccount}} {
		_, claimed, err := s.Begin(ctx, actor, in)
		requireErr(t, err, ErrDenied)
		if claimed {
			t.Fatalf("claimed for ineligible actor %v", actor)
		}
	}
	for _, edit := range []func(*Intent){
		func(i *Intent) { i.Transfer.USDC-- },
		func(i *Intent) { i.Transfer.MaxFee-- },
		func(i *Intent) { i.Transfer.Source = "different-source" },
		func(i *Intent) { i.Transfer.Destination = "different-destination" },
		func(i *Intent) { i.ExpiresAt = i.ExpiresAt.Add(time.Second) },
	} {
		changed := in
		edit(&changed)
		_, claimed, err := s.Begin(ctx, member, changed)
		requireErr(t, err, ErrConflict)
		if claimed {
			t.Fatal("claimed with altered approval parameters")
		}
	}
	changed := in
	changed.ID = "different-id"
	_, _, err = s.Begin(ctx, member, changed)
	requireErr(t, err, ErrDenied)
}

func TestConcurrentIdempotencyAndBudget(t *testing.T) {
	s, path := setup(t)
	other := openTestStore(t, path)
	ctx := t.Context()
	requireErr(t, s.SetPolicy(ctx, operator, limits), nil)
	intents := []Intent{intent("first"), intent("second")}
	for _, in := range intents {
		requireErr(t, s.Approve(ctx, human, in), nil)
	}

	start := make(chan struct{})
	results := make(chan string, 20)
	var wg sync.WaitGroup
	for i := range cap(results) {
		wg.Go(func() {
			<-start
			in := intents[i%2]
			record, claimed, err := []*Store{s, other}[(i/2)%2].Begin(ctx, member, in)
			switch {
			case errors.Is(err, ErrDenied):
				results <- "budget"
			case err != nil || record.State != Unknown || record.ID != in.ID:
				t.Errorf("Begin returned %v %v %v", record, claimed, err)
			case claimed:
				results <- in.ID
			default:
				results <- "duplicate"
			}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	var claims, duplicates, denied int
	for r := range results {
		switch r {
		case "duplicate":
			duplicates++
		case "budget":
			denied++
		default:
			claims++
		}
	}
	if claims != 1 || duplicates != 9 || denied != 10 {
		t.Fatalf("claims=%d, duplicates=%d, denied=%d", claims, duplicates, denied)
	}
}

type fakeObserver struct {
	want   Intent
	result Observation
	err    error
	calls  int
}

func (f *fakeObserver) Observe(_ context.Context, in Intent) (Observation, error) {
	f.calls++
	if f.want.ID != in.ID || f.want.Account != in.Account || f.want.Transfer != in.Transfer || !f.want.ExpiresAt.Equal(in.ExpiresAt) {
		return Observation{}, errors.New("observer received a different intent")
	}
	return f.result, f.err
}

func TestUncertainResultSurvivesRestartAndCut(t *testing.T) {
	s, path := setup(t)
	ctx := t.Context()
	requireErr(t, s.SetPolicy(ctx, operator, limits), nil)
	in, next := intent("first"), intent("next")
	requireErr(t, s.Approve(ctx, human, in), nil)
	requireErr(t, s.Approve(ctx, human, next), nil)
	r, claimed, err := s.Begin(ctx, member, in)
	if err != nil || !claimed || r.State != Unknown {
		t.Fatalf("not reserved before handoff: %v, %v, %v", r, claimed, err)
	}
	requireErr(t, s.Close(), nil)

	s = openTestStore(t, path)
	fake := &fakeObserver{want: in, err: errors.New("simulated provider timeout with private details")}
	requireErr(t, s.Reconcile(ctx, in.ID, fake), ErrLookup)
	requireErr(t, s.SetPolicy(ctx, operator, Policy{}), nil)
	_, _, err = s.Begin(ctx, member, next)
	requireErr(t, err, ErrDenied)
	_, _, err = s.Begin(ctx, member, in)
	requireErr(t, err, ErrDenied)

	assertOpen := func(want State) {
		t.Helper()
		open, err := s.Unsettled(ctx)
		if err != nil || len(open) != 1 || open[0].ID != in.ID || open[0].State != want {
			t.Fatalf("unsettled = %v, %v; want %s", open, err, want)
		}
	}
	assertOpen(Unknown)
	fake.err = nil
	fake.result = Observation{State: Failed}
	requireErr(t, s.Reconcile(ctx, in.ID, fake), ErrLookup)
	assertOpen(Unknown)
	fake.result = Observation{State: Pending}
	requireErr(t, s.Reconcile(ctx, in.ID, fake), nil)
	assertOpen(Pending)
	fake.result = Observation{State: Unknown}
	requireErr(t, s.Reconcile(ctx, in.ID, fake), nil)
	assertOpen(Pending)
	fake.result = Observation{State: Confirmed, ProofRef: "test-receipt"}
	requireErr(t, s.Reconcile(ctx, in.ID, fake), nil)
	requireErr(t, s.Reconcile(ctx, in.ID, fake), nil)
	if fake.calls != 5 {
		t.Fatalf("lookup called %d times", fake.calls)
	}
	open, err := s.Unsettled(ctx)
	if err != nil || len(open) != 0 {
		t.Fatalf("unsettled after confirmation = %v, %v", open, err)
	}

	requireErr(t, s.SetPolicy(ctx, operator, limits), nil)
	_, _, err = s.Begin(ctx, member, next)
	requireErr(t, err, ErrDenied)
	fresh := intent("fresh")
	requireErr(t, s.Approve(ctx, human, fresh), nil)
	_, _, err = s.Begin(ctx, member, fresh)
	requireErr(t, err, ErrDenied)
	r, claimed, err = s.Begin(ctx, member, in)
	if err != nil || claimed || r.State != Confirmed {
		t.Fatalf("final replay = %v, %v, %v", r, claimed, err)
	}

	var audit string
	err = s.db.QueryRowContext(ctx, `
		SELECT group_concat(actor || ':' || state || ':' || proof_ref, ',')
		FROM (SELECT actor, state, proof_ref FROM events WHERE operation_id = ? ORDER BY seq)
	`, in.ID).Scan(&audit)
	if err != nil || audit != "reviewer:approved:,member:unknown:,:pending:,:confirmed:test-receipt" {
		t.Fatalf("audit = %q, %v", audit, err)
	}
}

func TestOnlyFinalFailureReleasesReservation(t *testing.T) {
	s, _ := setup(t)
	ctx := t.Context()
	requireErr(t, s.SetPolicy(ctx, operator, limits), nil)
	in, next := intent("first"), intent("next")
	requireErr(t, s.Approve(ctx, human, in), nil)
	requireErr(t, s.Approve(ctx, human, next), nil)
	_, claimed, err := s.Begin(ctx, member, in)
	if err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	requireErr(t, s.Reconcile(ctx, in.ID, &fakeObserver{want: in, result: Observation{State: Unknown}}), nil)
	_, _, err = s.Begin(ctx, member, next)
	requireErr(t, err, ErrDenied)
	requireErr(t, s.Reconcile(ctx, in.ID, &fakeObserver{want: in, result: Observation{State: Failed, ProofRef: "final-failure"}}), nil)
	_, claimed, err = s.Begin(ctx, member, next)
	if err != nil || !claimed {
		t.Fatalf("next claim after final failure = %v, %v", claimed, err)
	}
	r, claimed, err := s.Begin(ctx, member, in)
	if err != nil || claimed || r.State != Failed {
		t.Fatalf("failed replay = %v, %v, %v", r, claimed, err)
	}
}
