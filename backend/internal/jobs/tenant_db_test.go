package jobs_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/billing/testenv"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
	"github.com/Ashomondi/ikonex-academy/backend/internal/jobs"
	"github.com/Ashomondi/ikonex-academy/backend/internal/notifications"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func openAppPool(t *testing.T, db *testenv.DB) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatalf("generate role suffix: %v", err)
	}
	roleName := "jobs_rls_" + hex.EncodeToString(random[:])
	rolePass := "jobs_rls_pass"
	ident := pgx.Identifier{roleName}.Sanitize()

	if _, err := db.Admin.Exec(ctx,
		"CREATE ROLE "+ident+" LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD '"+rolePass+"'",
	); err != nil {
		t.Fatalf("create app role: %v", err)
	}
	if _, err := db.Admin.Exec(ctx,
		"GRANT USAGE ON SCHEMA public TO "+ident+"; "+
			"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO "+ident,
	); err != nil {
		t.Fatalf("grant app role: %v", err)
	}

	cfg := db.Admin.Config().Copy()
	cfg.ConnConfig.User = roleName
	cfg.ConnConfig.Password = rolePass
	cfg.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open app pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = db.Admin.Exec(context.Background(),
			"REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA public FROM "+ident+"; "+
				"REVOKE USAGE ON SCHEMA public FROM "+ident+"; "+
				"DROP ROLE IF EXISTS "+ident)
	})
	return pool
}

func TestTenantDBAdapterIsolationAndRollback(t *testing.T) {
	db := testenv.New(t, true)
	ctx := context.Background()

	schoolA := db.SeedSchool(t, "11")
	schoolB := db.SeedSchool(t, "22")
	appPool := openAppPool(t, db)

	adapter, err := jobs.NewTenantDBAdapter(appPool)
	if err != nil {
		t.Fatalf("NewTenantDBAdapter: %v", err)
	}

	// 1. Missing and invalid school IDs fail closed.
	if err := adapter.WithSchoolTx(ctx, "", func(pgx.Tx) error { return nil }); err == nil {
		t.Fatal("expected error for empty school_id")
	}
	if err := adapter.WithSchoolTx(ctx, "not-a-uuid", func(pgx.Tx) error { return nil }); err == nil {
		t.Fatal("expected error for invalid school_id")
	}

	// 2. Verify School A sees its own membership and School B cannot see School A's membership under NOBYPASSRLS.
	var countA int
	if err := adapter.WithSchoolTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM memberships WHERE user_id = $1`, schoolA.UserID).Scan(&countA)
	}); err != nil {
		t.Fatalf("school A query: %v", err)
	}
	if countA != 1 {
		t.Fatalf("expected 1 membership visible in school A, got %d", countA)
	}

	var countB int
	if err := adapter.WithSchoolTx(ctx, schoolB.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM memberships WHERE user_id = $1`, schoolA.UserID).Scan(&countB)
	}); err != nil {
		t.Fatalf("school B query: %v", err)
	}
	if countB != 0 {
		t.Fatalf("cross-tenant leak: school B saw %d memberships from school A", countB)
	}

	// 3. Rollback discards writes on error.
	sentinel := errors.New("abort tx")
	err = adapter.WithSchoolTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO in_app_notifications (school_id, recipient_user_id, category, title, body, metadata)
			VALUES ($1, $2, 'system', 'Rollback test', 'Should roll back', '{}'::jsonb)`, schoolA.ID, schoolA.UserID); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	var notifCount int
	if err := adapter.WithSchoolTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM in_app_notifications WHERE title = 'Rollback test'`).Scan(&notifCount)
	}); err != nil {
		t.Fatalf("count notifications: %v", err)
	}
	if notifCount != 0 {
		t.Fatalf("expected 0 notifications after rollback, got %d", notifCount)
	}

	// 4. Concurrent tenant jobs remain isolated across pooled connections.
	tenantDB := adapter.AsContractsTenantDB()
	var wg sync.WaitGroup
	errCh := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		isA := i%2 == 0
		go func(useA bool) {
			defer wg.Done()
			sid := schoolB.ID
			want := 0
			if useA {
				sid = schoolA.ID
				want = 1
			}
			err := tenantDB.WithTenantTx(ctx, contracts.Principal{
				SchoolID: sid, UserID: schoolA.UserID, MembershipID: schoolA.MembershipID, Role: "parent",
			}, func(tx pgx.Tx) error {
				var got int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM memberships WHERE user_id = $1`, schoolA.UserID).Scan(&got); err != nil {
					return err
				}
				if got != want {
					return errors.New("concurrent RLS isolation mismatch")
				}
				return nil
			})
			if err != nil {
				errCh <- err
			}
		}(isA)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent tenant tx error: %v", err)
	}
}

type recordingBillingPollQueue struct {
	mu    sync.Mutex
	tasks []billing.STKPollTask
	err   error
}

func (q *recordingBillingPollQueue) EnqueueSTKPoll(_ context.Context, task billing.STKPollTask, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return q.err
	}
	q.tasks = append(q.tasks, task)
	return nil
}

func TestSTKRecoveryAndEncryptedPasskeyPollingAcrossSchoolsUnderRLS(t *testing.T) {
	db := testenv.New(t, true)
	ctx := context.Background()

	schoolA := db.SeedSchool(t, "11")
	schoolB := db.SeedSchool(t, "22")
	appPool := openAppPool(t, db)

	adapter, err := jobs.NewTenantDBAdapter(appPool)
	if err != nil {
		t.Fatalf("NewTenantDBAdapter: %v", err)
	}

	// Build real AES-256-GCM passkey cipher and encrypt distinct passkeys per school.
	rawKey := make([]byte, 32)
	for i := range rawKey {
		rawKey[i] = byte(i + 11)
	}
	cipher, err := billing.NewPasskeyCipher(base64.StdEncoding.EncodeToString(rawKey))
	if err != nil {
		t.Fatalf("NewPasskeyCipher: %v", err)
	}
	passkeyA := "school-a-secret-passkey"
	passkeyB := "school-b-secret-passkey"
	encA, err := cipher.Encrypt(passkeyA)
	if err != nil {
		t.Fatal(err)
	}
	encB, err := cipher.Encrypt(passkeyB)
	if err != nil {
		t.Fatal(err)
	}

	// Seed school M-Pesa configs with real encrypted passkeys.
	if _, err := db.Admin.Exec(ctx, `
		INSERT INTO school_mpesa_configs(school_id, shortcode, environment, passkey_encrypted, test_payment_verified)
		VALUES ($1, '600101', 'sandbox', $2, true),
		       ($3, '600202', 'sandbox', $4, true)`,
		schoolA.ID, encA, schoolB.ID, encB,
	); err != nil {
		t.Fatalf("seed school_mpesa_configs: %v", err)
	}

	// Seed stranded (pending, poll_scheduled=FALSE), succeeded, and failed STK requests.
	var strandedA, succeededA, failedA, strandedB string
	if err := db.Admin.QueryRow(ctx, `
		INSERT INTO mpesa_stk_requests(school_id, student_id, guardian_user_id, amount, phone_number, checkout_request_id, status, poll_scheduled)
		VALUES ($1, $2, $3, 1500.00, '+254712345678', 'ws_CO_STRANDED_A', 'pending', FALSE)
		RETURNING id`, schoolA.ID, schoolA.StudentID, schoolA.UserID).Scan(&strandedA); err != nil {
		t.Fatalf("seed strandedA: %v", err)
	}
	if err := db.Admin.QueryRow(ctx, `
		INSERT INTO mpesa_stk_requests(school_id, student_id, guardian_user_id, amount, phone_number, checkout_request_id, status, poll_scheduled)
		VALUES ($1, $2, $3, 1500.00, '+254712345678', 'ws_CO_SUCCEEDED_A', 'succeeded', FALSE)
		RETURNING id`, schoolA.ID, schoolA.StudentID, schoolA.UserID).Scan(&succeededA); err != nil {
		t.Fatalf("seed succeededA: %v", err)
	}
	if err := db.Admin.QueryRow(ctx, `
		INSERT INTO mpesa_stk_requests(school_id, student_id, guardian_user_id, amount, phone_number, checkout_request_id, status, poll_scheduled)
		VALUES ($1, $2, $3, 1500.00, '+254712345678', 'ws_CO_FAILED_A', 'failed', FALSE)
		RETURNING id`, schoolA.ID, schoolA.StudentID, schoolA.UserID).Scan(&failedA); err != nil {
		t.Fatalf("seed failedA: %v", err)
	}
	if err := db.Admin.QueryRow(ctx, `
		INSERT INTO mpesa_stk_requests(school_id, student_id, guardian_user_id, amount, phone_number, checkout_request_id, status, poll_scheduled)
		VALUES ($1, $2, $3, 2500.00, '+254712345679', 'ws_CO_STRANDED_B', 'pending', FALSE)
		RETURNING id`, schoolB.ID, schoolB.StudentID, schoolB.UserID).Scan(&strandedB); err != nil {
		t.Fatalf("seed strandedB: %v", err)
	}
	_ = succeededA
	_ = failedA

	fixedNow := time.Date(2026, 2, 10, 22, 0, 0, 0, time.UTC)
	expectedTS := billing.DarajaTimestamp(fixedNow)
	seenPasswords := make(map[string]string)
	darajaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/v1/generate":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok_abc"}`))
		case "/mpesa/stkpushquery/v1/query":
			var body struct {
				BusinessShortCode string `json:"BusinessShortCode"`
				Password          string `json:"Password"`
				CheckoutRequestID string `json:"CheckoutRequestID"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenPasswords[body.BusinessShortCode] = body.Password
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MerchantRequestID":"m1","CheckoutRequestID":"` + body.CheckoutRequestID + `","ResultCode":"0","ResultDesc":"ok","MpesaReceiptNumber":"RCPT_` + body.BusinessShortCode + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer darajaServer.Close()

	queue := &recordingBillingPollQueue{}
	tenantDB := adapter.AsContractsTenantDB()
	billingSvc := &billing.Service{
		DB:       tenantDB,
		SystemDB: adapter.WithSchoolTx,
		Audit:    billing.NewPostgresAuditLogger(),
		Notifier: &notifications.Service{DB: tenantDB},
		Daraja: &billing.HTTPDarajaClient{
			BaseURL:        darajaServer.URL,
			ConsumerKey:    "ck",
			ConsumerSecret: "cs",
			DecryptPasskey: cipher.Decrypt,
			HTTPClient:     darajaServer.Client(),
			Now:            func() time.Time { return fixedNow },
		},
		PollQueue: queue,
		Now:       func() time.Time { return fixedNow },
	}

	recoveryHandler := jobs.HandleSTKRecovery(jobs.WorkerDeps{
		STKRecovery:  billingSvc,
		SchoolLister: adapter,
	})
	recoveryTask, err := jobs.NewSTKRecoveryTask()
	if err != nil {
		t.Fatal(err)
	}

	// 1. Redis enqueue failure leaves poll_scheduled=FALSE so attempts remain recoverable.
	queue.err = errors.New("redis temporarily unavailable")
	if err := recoveryHandler(ctx, recoveryTask); err == nil {
		t.Fatal("expected error when poll queue fails during recovery")
	}
	var scheduledA bool
	if err := adapter.WithSchoolTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT poll_scheduled FROM mpesa_stk_requests WHERE id = $1`, strandedA).Scan(&scheduledA)
	}); err != nil {
		t.Fatal(err)
	}
	if scheduledA {
		t.Fatal("poll_scheduled must remain FALSE when queue enqueue fails")
	}

	// 2. Successful recovery discovers ONLY pending poll_scheduled=FALSE rows across schools.
	queue.err = nil
	if err := recoveryHandler(ctx, recoveryTask); err != nil {
		t.Fatalf("HandleSTKRecovery failed: %v", err)
	}
	if len(queue.tasks) != 2 {
		t.Fatalf("expected exactly 2 recovered polls (1 per school, ignoring succeeded/failed), got %d: %+v", len(queue.tasks), queue.tasks)
	}

	// 3. Repeated recovery sweep does not create duplicate polls.
	if err := recoveryHandler(ctx, recoveryTask); err != nil {
		t.Fatalf("second HandleSTKRecovery failed: %v", err)
	}
	if len(queue.tasks) != 2 {
		t.Fatalf("expected 0 duplicate polls on second sweep, got %d total", len(queue.tasks))
	}

	// 4. Execute HandleSTKPoll for each recovered attempt and verify each school's
	// encrypted passkey was decrypted accurately under NOBYPASSRLS.
	pollHandler := jobs.HandleSTKPoll(jobs.WorkerDeps{
		STKPoller: billingSvc,
		TenantDB:  adapter,
	})
	for _, task := range queue.tasks {
		asynqTask, err := jobs.NewSTKPollTask(task.SchoolID, task.STKRequestID, task.CheckoutRequestID)
		if err != nil {
			t.Fatal(err)
		}
		if err := pollHandler(ctx, asynqTask); err != nil {
			t.Fatalf("HandleSTKPoll for school=%s req=%s: %v", task.SchoolID, task.STKRequestID, err)
		}
	}

	wantPassA := base64.StdEncoding.EncodeToString([]byte("600101" + passkeyA + expectedTS))
	wantPassB := base64.StdEncoding.EncodeToString([]byte("600202" + passkeyB + expectedTS))
	if seenPasswords["600101"] != wantPassA {
		t.Fatalf("school A Daraja password mismatch: got %q, want %q", seenPasswords["600101"], wantPassA)
	}
	if seenPasswords["600202"] != wantPassB {
		t.Fatalf("school B Daraja password mismatch: got %q, want %q", seenPasswords["600202"], wantPassB)
	}
	_ = asynq.SkipRetry
}
