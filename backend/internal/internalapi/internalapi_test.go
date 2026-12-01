package internalapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/billing/testenv"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
	"github.com/Ashomondi/ikonex-academy/backend/internal/notifications"
	"github.com/jackc/pgx/v5"
)

type stubAcademics struct {
	attendance internalapi.AttendanceSummary
	marks      internalapi.MarksSummary
}

func (s *stubAcademics) GetStudentAttendanceSummary(_ context.Context, _, studentID string) (internalapi.AttendanceSummary, error) {
	out := s.attendance
	out.StudentID = studentID
	return out, nil
}

func (s *stubAcademics) GetStudentMarksSummary(_ context.Context, _, studentID string) (internalapi.MarksSummary, error) {
	out := s.marks
	out.StudentID = studentID
	return out, nil
}

type stubDaraja struct{}

func (d *stubDaraja) InitiateSTKPush(_ context.Context, req billing.DarajaSTKPushRequest) (billing.DarajaSTKPushResponse, error) {
	return billing.DarajaSTKPushResponse{
		MerchantRequestID: "MR-INT-001",
		CheckoutRequestID: "ws_CO_INT_001",
		ResponseCode:      "0",
		ResponseDesc:      "Success. Request accepted for processing",
		CustomerMessage:   "Ref:" + req.AccountReference,
	}, nil
}

func (d *stubDaraja) QuerySTKStatus(_ context.Context, req billing.DarajaSTKQueryRequest) (billing.DarajaSTKQueryResponse, error) {
	return billing.DarajaSTKQueryResponse{
		CheckoutRequestID: req.CheckoutRequestID,
		ResultCode:        0,
		ResultDesc:        "Processed",
	}, nil
}

type stubPollQueue struct{}

func (stubPollQueue) EnqueueSTKPoll(context.Context, billing.STKPollTask, time.Duration) error {
	return nil
}

func TestUserContextSignerAndVerifier(t *testing.T) {
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	token := "internal-secret-token-dev05"
	validCtx := internalapi.UserContext{
		UserID:       "11111111-1111-4111-8111-111111111111",
		SchoolID:     "22222222-2222-4222-8222-222222222222",
		MembershipID: "33333333-3333-4333-8333-333333333333",
		Role:         "parent",
		Channel:      "whatsapp",
		SessionID:    "44444444-4444-4444-8444-444444444444",
		Exp:          now.Add(5 * time.Minute).Unix(),
	}

	signed, err := internalapi.SignUserContext(validCtx, token)
	if err != nil {
		t.Fatalf("SignUserContext failed: %v", err)
	}
	parts := strings.Split(signed, ".")
	if len(parts) != 2 || len(parts[1]) != 64 {
		t.Fatalf("unexpected signed format: %q", signed)
	}

	parsed, err := internalapi.VerifyUserContext(signed, token, now)
	if err != nil {
		t.Fatalf("VerifyUserContext failed: %v", err)
	}
	if parsed != validCtx {
		t.Fatalf("parsed context mismatch: got %+v, want %+v", parsed, validCtx)
	}

	// Tampered signature must fail
	if _, err := internalapi.VerifyUserContext(parts[0]+".00"+parts[1][2:], token, now); err == nil {
		t.Fatal("expected tampered signature to fail verification")
	}

	// Tampered payload with original signature must fail before trusting JSON
	if _, err := internalapi.VerifyUserContext("e30."+parts[1], token, now); err == nil {
		t.Fatal("expected tampered payload to fail verification")
	}

	// Wrong service token must fail
	if _, err := internalapi.VerifyUserContext(signed, "wrong-secret", now); err == nil {
		t.Fatal("expected wrong service token to fail verification")
	}

	// Expired context must fail
	if _, err := internalapi.VerifyUserContext(signed, token, now.Add(6*time.Minute)); err == nil {
		t.Fatal("expected expired user context to fail verification")
	}

	// Missing session_id on whatsapp channel must fail during signing
	invalidWA := validCtx
	invalidWA.SessionID = ""
	if _, err := internalapi.SignUserContext(invalidWA, token); err == nil {
		t.Fatal("expected whatsapp context without session_id to fail signing")
	}
}

func TestInternalAPIEndpointsAuthOwnershipMarksGuardAndChatProxy(t *testing.T) {
	db := testenv.New(t, true)
	schoolA := db.SeedSchool(t, "01")
	schoolB := db.SeedSchool(t, "02")
	ctx := context.Background()

	if _, err := db.Admin.Exec(ctx, `ALTER TABLE users ADD COLUMN IF NOT EXISTS chat_payment_paused_until TIMESTAMPTZ`); err != nil {
		t.Fatalf("alter users: %v", err)
	}
	if _, err := db.Admin.Exec(ctx, `
		INSERT INTO school_mpesa_configs(school_id, shortcode, environment, passkey_encrypted, test_payment_verified)
		VALUES ($1, '600001', 'sandbox', 'enc:passkey-school-a', true)`,
		schoolA.ID,
	); err != nil {
		t.Fatalf("seed school_mpesa_configs: %v", err)
	}

	bursarUserID := "91010000-0000-4000-8000-000000000079"
	bursarMembID := "91010000-0000-4000-8000-000000000080"
	parentBUserID := "91010000-0000-4000-8000-000000000081"
	parentBMembID := "91010000-0000-4000-8000-000000000082"
	sessionAID := "91010000-0000-4000-8000-000000000083"
	sessionBID := "91010000-0000-4000-8000-000000000084"
	inAppSessionAID := "91010000-0000-4000-8000-000000000086"
	student2ID := "91010000-0000-4000-8000-000000000085"
	now := time.Date(2026, 5, 11, 10, 0, 0, 0, time.UTC)

	if _, err := db.Admin.Exec(ctx, `
		INSERT INTO users (id, phone_number, full_name, is_active)
		VALUES ($1, '+254799000111', 'Bursar A', TRUE),
		       ($2, '+254799111222', 'Parent B', TRUE)`,
		bursarUserID, parentBUserID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}

	const delegatedTokenA = "delegated-wa-session-token-a"
	const delegatedTokenB = "delegated-wa-session-token-b"
	const delegatedInAppTokenA = "delegated-inapp-session-token-a"
	err := db.WithTenantTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO memberships (id, school_id, user_id, role, status)
			VALUES ($1, $2, $3, 'bursar', 'active'),
			       ($4, $2, $5, 'parent', 'active')`,
			bursarMembID, schoolA.ID, bursarUserID,
			parentBMembID, parentBUserID,
		); err != nil {
			return err
		}
		// Grant billing.fee_structures.manage badge permission to Bursar A
		if _, err := tx.Exec(ctx, `
			WITH perm AS (
				INSERT INTO permissions (code, name, category)
				VALUES ('billing.fee_structures.manage', 'Manage fee structures', 'billing')
				ON CONFLICT (code) DO UPDATE SET name = EXCLUDED.name
				RETURNING id
			), b AS (
				INSERT INTO badges (school_id, name, slug, scope_type)
				VALUES ($1, 'Bursar Fee Manager', 'bursar_fee_mgr', 'none')
				ON CONFLICT (school_id, slug) DO UPDATE SET name = EXCLUDED.name
				RETURNING id
			), bp AS (
				INSERT INTO badge_permissions (badge_id, permission_id)
				SELECT b.id, perm.id FROM b, perm
				ON CONFLICT DO NOTHING
			)
			INSERT INTO membership_badges (membership_id, badge_id)
			SELECT $2, b.id FROM b`,
			schoolA.ID, bursarMembID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO students (id, school_id, admission_number, full_name, dob, gender, current_class_id)
			VALUES ($1, $2, 'DEMO-002', 'Second Student', '2013-02-02', 'male', $3)`,
			student2ID, schoolA.ID, schoolA.ClassID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO student_guardians (school_id, student_id, user_id, relationship)
			VALUES ($1, $2, $3, 'mother')`,
			schoolA.ID, student2ID, parentBUserID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat_sessions (
				id, school_id, channel, sender_wa_number, state, student_id, guardian_user_id, access_token_hash, verified_at, expires_at
			) VALUES
				($1, $2, 'whatsapp', '+254711000111', 'VERIFIED', $3, $4, $5, $6, $7),
				($8, $2, 'whatsapp', '+254799111222', 'VERIFIED', $9, $10, $11, $6, $7),
				($12, $2, 'in_app', NULL, 'VERIFIED', $3, $4, $13, $6, $7)`,
			sessionAID, schoolA.ID, schoolA.StudentID, schoolA.UserID, internalapi.HashDelegatedToken(delegatedTokenA), now, now.Add(6*time.Hour),
			sessionBID, student2ID, parentBUserID, internalapi.HashDelegatedToken(delegatedTokenB),
			inAppSessionAID, internalapi.HashDelegatedToken(delegatedInAppTokenA),
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed internalapi fixtures: %v", err)
	}

	tenantDB := contracts.TenantTxFunc(db.WithTenantTx)
	billingSvc := &billing.Service{
		DB:        tenantDB,
		SystemDB:  db.WithTenantTx,
		Audit:     billing.NewPostgresAuditLogger(),
		Notifier:  &notifications.Service{DB: tenantDB},
		Daraja:    &stubDaraja{},
		PollQueue: stubPollQueue{},
		Now:       func() time.Time { return now },
	}
	adminPrincipal := contracts.Principal{
		UserID:       bursarUserID,
		SchoolID:     schoolA.ID,
		MembershipID: bursarMembID,
		Role:         "bursar",
	}
	structure, err := billingSvc.LoadFeeStructure(ctx, adminPrincipal, billing.LoadFeeStructureInput{
		AcademicYearID: schoolA.YearID,
		GradeLevelID:   schoolA.GradeID,
		TermID:         schoolA.TermID,
		BoardingStatus: "all",
		Items: []billing.FeeItemInput{
			{Title: "Tuition", Amount: json.RawMessage(`"12000.00"`)},
		},
	})
	if err != nil {
		t.Fatalf("LoadFeeStructure: %v", err)
	}
	if err := db.WithTenantTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		return billingSvc.ChargeStudent(ctx, tx, schoolA.StudentID, structure.FeePeriodID)
	}); err != nil {
		t.Fatalf("ChargeStudent: %v", err)
	}

	academicsStub := &stubAcademics{
		attendance: internalapi.AttendanceSummary{
			TermID:          schoolA.TermID,
			PresentDays:     42,
			AbsentDays:      2,
			LateDays:        1,
			TotalRecorded:   45,
			LastRollCallDay: "2026-05-11",
		},
		marks: internalapi.MarksSummary{
			TermID:   schoolA.TermID,
			Released: true,
			Subjects: []internalapi.SubjectMarkSummary{
				{Subject: "Mathematics", PerformanceLevel: "EE", TeacherComments: "Excellent"},
			},
		},
	}

	var capturedAIToken, capturedAICtxHeader, capturedDelegatedHeader string
	var capturedAIBody map[string]any
	aiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ai/parent-query" {
			http.NotFound(w, r)
			return
		}
		capturedAIToken = internalapi.ExtractServiceToken(r)
		capturedAICtxHeader = r.Header.Get(internalapi.HeaderUserContext)
		capturedDelegatedHeader = r.Header.Get(internalapi.HeaderDelegatedSession)
		_ = json.NewDecoder(r.Body).Decode(&capturedAIBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"reply":"Jambo! Your fee balance is KES 12,000.00."}`))
	}))
	defer aiServer.Close()

	const serviceToken = "dev05-internal-token-secret"
	const aiToken = "dev05-outgoing-ai-token-secret"
	const signingKey = "dev05-hmac-context-signing-key"
	svc := &internalapi.Service{
		DB:                       tenantDB,
		Billing:                  billingSvc,
		Academics:                academicsStub,
		InternalServiceToken:     serviceToken,
		AIServiceToken:           aiToken,
		ContextSigningKey:        signingKey,
		Environment:              "test",
		AIServiceBaseURL:         aiServer.URL + "/api/v1/ai",
		PortalBaseURL:            "https://portal.ikonex.test",
		AllowInsecureAITransport: true,
		HTTPClient:               aiServer.Client(),
		Now:                      func() time.Time { return now },
	}

	var activePrincipal contracts.Principal
	mux := http.NewServeMux()
	internalapi.RegisterRoutes(mux, svc, func(*http.Request) (contracts.Principal, error) {
		if activePrincipal.UserID == "" {
			return contracts.Principal{}, contracts.Fail(http.StatusUnauthorized, "UNAUTHORIZED", "missing principal")
		}
		return activePrincipal, nil
	})

	makeSignedHeader := func(channel string) string {
		t.Helper()
		sid := sessionAID
		if channel == "in_app" {
			sid = inAppSessionAID
		}
		uctx := internalapi.UserContext{
			UserID:       schoolA.UserID,
			SchoolID:     schoolA.ID,
			MembershipID: schoolA.MembershipID,
			Role:         "parent",
			Channel:      channel,
			SessionID:    sid,
			Exp:          now.Add(5 * time.Minute).Unix(),
		}
		signed, err := internalapi.SignUserContext(uctx, signingKey)
		if err != nil {
			t.Fatalf("SignUserContext: %v", err)
		}
		return signed
	}

	doInternalWithSession := func(method, path, token, userCtx, delegated string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set(internalapi.HeaderAuthorization, "Bearer "+token)
		}
		if userCtx != "" {
			req.Header.Set(internalapi.HeaderUserContext, userCtx)
			req.Header.Set(internalapi.HeaderDelegatedSession, delegated)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	doInternal := func(method, path, token, userCtx string, body []byte) *httptest.ResponseRecorder {
		return doInternalWithSession(method, path, token, userCtx, delegatedTokenA, body)
	}

	// 1. Missing/invalid service token, bad signature, or missing X-Delegated-Session -> 401
	recNoToken := doInternal(http.MethodGet, "/api/v1/internal/school-profile", "", makeSignedHeader("whatsapp"), nil)
	if recNoToken.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", recNoToken.Code)
	}
	recBadSig := doInternal(http.MethodGet, "/api/v1/internal/school-profile", serviceToken, makeSignedHeader("whatsapp")+"bad", nil)
	if recBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature status = %d, want 401", recBadSig.Code)
	}
	reqNoDelegated := httptest.NewRequest(http.MethodGet, "/api/v1/internal/school-profile", nil)
	reqNoDelegated.Header.Set(internalapi.HeaderAuthorization, "Bearer "+serviceToken)
	reqNoDelegated.Header.Set(internalapi.HeaderUserContext, makeSignedHeader("whatsapp"))
	recNoDelegated := httptest.NewRecorder()
	mux.ServeHTTP(recNoDelegated, reqNoDelegated)
	if recNoDelegated.Code != http.StatusUnauthorized {
		t.Fatalf("missing X-Delegated-Session status = %d, want 401", recNoDelegated.Code)
	}

	// 2. GET /api/v1/internal/school-profile -> 200
	recProfile := doInternal(http.MethodGet, "/api/v1/internal/school-profile", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recProfile.Code != http.StatusOK || !strings.Contains(recProfile.Body.String(), schoolA.ID) {
		t.Fatalf("school-profile status = %d, body = %s", recProfile.Code, recProfile.Body.String())
	}

	// 3. GET /api/v1/internal/parents/{user_id}/children -> 200 for self, 403 for another parent
	recChildren := doInternal(http.MethodGet, "/api/v1/internal/parents/"+schoolA.UserID+"/children", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recChildren.Code != http.StatusOK || !strings.Contains(recChildren.Body.String(), schoolA.StudentID) || strings.Contains(recChildren.Body.String(), student2ID) {
		t.Fatalf("parent children status = %d, body = %s", recChildren.Code, recChildren.Body.String())
	}
	recOtherParentChildren := doInternal(http.MethodGet, "/api/v1/internal/parents/"+parentBUserID+"/children", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recOtherParentChildren.Code != http.StatusForbidden {
		t.Fatalf("other parent children status = %d, want 403", recOtherParentChildren.Code)
	}

	// 4. GET /api/v1/internal/students/{id}/fee-balance -> 200 for own child, 403 for Parent B's child, 404 for School B's child
	recFeeOwn := doInternal(http.MethodGet, "/api/v1/internal/students/"+schoolA.StudentID+"/fee-balance", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recFeeOwn.Code != http.StatusOK || !strings.Contains(recFeeOwn.Body.String(), `"current_balance":"12000.00"`) {
		t.Fatalf("own child fee-balance status = %d, body = %s", recFeeOwn.Code, recFeeOwn.Body.String())
	}
	recFeeOtherChild := doInternal(http.MethodGet, "/api/v1/internal/students/"+student2ID+"/fee-balance", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recFeeOtherChild.Code != http.StatusForbidden {
		t.Fatalf("other parent child fee-balance status = %d, want 403", recFeeOtherChild.Code)
	}
	recFeeCrossSchool := doInternal(http.MethodGet, "/api/v1/internal/students/"+schoolB.StudentID+"/fee-balance", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recFeeCrossSchool.Code != http.StatusNotFound {
		t.Fatalf("cross-school child fee-balance status = %d, want 404", recFeeCrossSchool.Code)
	}

	// 5. GET /api/v1/internal/students/{id}/attendance-summary -> 200 for own child, 403 for Parent B's child
	recAttOwn := doInternal(http.MethodGet, "/api/v1/internal/students/"+schoolA.StudentID+"/attendance-summary", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recAttOwn.Code != http.StatusOK || !strings.Contains(recAttOwn.Body.String(), `"present_days":42`) {
		t.Fatalf("attendance-summary status = %d, body = %s", recAttOwn.Code, recAttOwn.Body.String())
	}
	recAttOther := doInternal(http.MethodGet, "/api/v1/internal/students/"+student2ID+"/attendance-summary", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recAttOther.Code != http.StatusForbidden {
		t.Fatalf("other child attendance-summary status = %d, want 403", recAttOther.Code)
	}

	// 6. GET /api/v1/internal/students/{id}/marks-summary -> WhatsApp minimal-facts guard vs in_app full marks
	recMarksWA := doInternal(http.MethodGet, "/api/v1/internal/students/"+schoolA.StudentID+"/marks-summary", serviceToken, makeSignedHeader("whatsapp"), nil)
	if recMarksWA.Code != http.StatusOK {
		t.Fatalf("whatsapp marks-summary status = %d, body = %s", recMarksWA.Code, recMarksWA.Body.String())
	}
	if strings.Contains(recMarksWA.Body.String(), "Mathematics") || !strings.Contains(recMarksWA.Body.String(), "https://portal.ikonex.test/parent/results") {
		t.Fatalf("expected WhatsApp marks guard to suppress subjects and return portal URL, got %s", recMarksWA.Body.String())
	}

	recMarksInApp := doInternalWithSession(http.MethodGet, "/api/v1/internal/students/"+schoolA.StudentID+"/marks-summary", serviceToken, makeSignedHeader("in_app"), delegatedInAppTokenA, nil)
	if recMarksInApp.Code != http.StatusOK || !strings.Contains(recMarksInApp.Body.String(), "Mathematics") {
		t.Fatalf("in_app marks-summary status = %d, body = %s", recMarksInApp.Code, recMarksInApp.Body.String())
	}

	// 7. POST /api/v1/internal/payments/stk-push -> requires parent_confirmed=true, registered phone, is_fee_payer=TRUE & enforces 24h freeze
	unconfirmedBody := []byte(`{"student_id":"` + schoolA.StudentID + `","amount":500000,"phone_number":"+254700000001","parent_confirmed":false}`)
	recUnconfirmed := doInternal(http.MethodPost, "/api/v1/internal/payments/stk-push", serviceToken, makeSignedHeader("whatsapp"), unconfirmedBody)
	if recUnconfirmed.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unconfirmed internal stk-push status = %d, want 422", recUnconfirmed.Code)
	}

	overridePhoneBody := []byte(`{"student_id":"` + schoolA.StudentID + `","amount":500000,"phone_number":"+254712345678","parent_confirmed":true}`)
	recOverride := doInternal(http.MethodPost, "/api/v1/internal/payments/stk-push", serviceToken, makeSignedHeader("whatsapp"), overridePhoneBody)
	if recOverride.Code != http.StatusUnprocessableEntity || !strings.Contains(recOverride.Body.String(), "CHAT_PHONE_OVERRIDE_FORBIDDEN") {
		t.Fatalf("expected 422 CHAT_PHONE_OVERRIDE_FORBIDDEN, got %d (%s)", recOverride.Code, recOverride.Body.String())
	}

	confirmedBody := []byte(`{"student_id":"` + schoolA.StudentID + `","amount":500000,"phone_number":"+254700000001","parent_confirmed":true}`)
	recSTK := doInternal(http.MethodPost, "/api/v1/internal/payments/stk-push", serviceToken, makeSignedHeader("whatsapp"), confirmedBody)
	if recSTK.Code != http.StatusAccepted || !strings.Contains(recSTK.Body.String(), `"account_reference":"DEMO-001"`) {
		t.Fatalf("confirmed internal stk-push status = %d, body = %s", recSTK.Code, recSTK.Body.String())
	}

	// Non-fee-payer guardian cannot initiate STK push through internal AI gateway
	if _, err := db.Admin.Exec(ctx, `UPDATE student_guardians SET is_fee_payer = FALSE WHERE school_id = $1 AND student_id = $2 AND user_id = $3`, schoolA.ID, schoolA.StudentID, schoolA.UserID); err != nil {
		t.Fatal(err)
	}
	recNonPayerSTK := doInternal(http.MethodPost, "/api/v1/internal/payments/stk-push", serviceToken, makeSignedHeader("whatsapp"), confirmedBody)
	if recNonPayerSTK.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-fee-paying guardian internal STK push, got %d (%s)", recNonPayerSTK.Code, recNonPayerSTK.Body.String())
	}
	if _, err := db.Admin.Exec(ctx, `UPDATE student_guardians SET is_fee_payer = TRUE WHERE school_id = $1 AND student_id = $2 AND user_id = $3`, schoolA.ID, schoolA.StudentID, schoolA.UserID); err != nil {
		t.Fatal(err)
	}

	// Set chat_payment_paused_until -> internal stk-push must return 403 CHAT_PAYMENT_PAUSED_PHONE_CHANGE
	if _, err := db.Admin.Exec(ctx, `UPDATE users SET chat_payment_paused_until = $1 WHERE id = $2`, now.Add(23*time.Hour), schoolA.UserID); err != nil {
		t.Fatalf("update chat_payment_paused_until: %v", err)
	}
	recFrozenSTK := doInternal(http.MethodPost, "/api/v1/internal/payments/stk-push", serviceToken, makeSignedHeader("whatsapp"), confirmedBody)
	if recFrozenSTK.Code != http.StatusForbidden || !strings.Contains(recFrozenSTK.Body.String(), "CHAT_PAYMENT_PAUSED_PHONE_CHANGE") {
		t.Fatalf("expected 403 CHAT_PAYMENT_PAUSED_PHONE_CHANGE, got %d (%s)", recFrozenSTK.Code, recFrozenSTK.Body.String())
	}

	// 8. POST /api/v1/internal/ai/audit-log -> persists and strips secrets/tokens/OTPs from metadata
	auditPayload := []byte(`{
		"session_id": "` + sessionAID + `",
		"feature": "parent_assistant",
		"intent": "check_fee_balance",
		"endpoints_read": ["/api/v1/internal/students/` + schoolA.StudentID + `/fee-balance"],
		"action_taken": "answered_balance",
		"metadata": {
			"latency_ms": 140,
			"internal_service_token": "should-be-stripped",
			"otp_code": "123456",
			"x-user-context": "should-also-be-stripped"
		}
	}`)
	recAudit := doInternal(http.MethodPost, "/api/v1/internal/ai/audit-log", serviceToken, makeSignedHeader("whatsapp"), auditPayload)
	if recAudit.Code != http.StatusCreated {
		t.Fatalf("ai audit-log status = %d, body = %s", recAudit.Code, recAudit.Body.String())
	}
	var auditResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recAudit.Body.Bytes(), &auditResp); err != nil || auditResp.Data.ID == "" {
		t.Fatalf("parse audit response: %v (%s)", err, recAudit.Body.String())
	}
	var storedMeta string
	err = db.WithTenantTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT metadata::text FROM ai_action_logs WHERE school_id = $1 AND id = $2`, schoolA.ID, auditResp.Data.ID).Scan(&storedMeta)
	})
	if err != nil {
		t.Fatalf("query ai_action_logs: %v", err)
	}
	if strings.Contains(storedMeta, "should-be-stripped") || strings.Contains(storedMeta, "123456") || !strings.Contains(storedMeta, "latency_ms") {
		t.Fatalf("expected sensitive keys stripped from ai_action_logs metadata, got %s", storedMeta)
	}

	// Verify mandatory gateway audit entries were persisted for internal reads and STK push
	var mandatoryAuditCount int
	err = db.WithTenantTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM ai_action_logs
			WHERE school_id = $1
			  AND action_taken IN (
				'read_school_profile',
				'read_parent_children',
				'read_fee_balance',
				'read_attendance_summary',
				'read_marks_summary',
				'stk_push_attempted',
				'stk_push_accepted'
			  )`, schoolA.ID).Scan(&mandatoryAuditCount)
	})
	if err != nil || mandatoryAuditCount < 7 {
		t.Fatalf("expected >= 7 mandatory gateway audit rows, got %d (err=%v)", mandatoryAuditCount, err)
	}

	// 9. POST /api/v1/chat/message -> authenticates in-app parent, signs X-User-Context, and forwards to AI service
	activePrincipal = contracts.Principal{
		UserID:       schoolA.UserID,
		SchoolID:     schoolA.ID,
		MembershipID: schoolA.MembershipID,
		Role:         "parent",
	}
	chatReq := httptest.NewRequest(http.MethodPost, "/api/v1/chat/message", bytes.NewReader([]byte(`{
		"student_id": "`+schoolA.StudentID+`",
		"message": "How much do I owe for Term 1?"
	}`)))
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	mux.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK || !strings.Contains(chatRec.Body.String(), "KES 12,000.00") {
		t.Fatalf("chat proxy status = %d, body = %s", chatRec.Code, chatRec.Body.String())
	}
	if capturedAIToken != aiToken {
		t.Fatalf("captured AI service token = %q, want %q", capturedAIToken, aiToken)
	}
	if capturedDelegatedHeader == "" {
		t.Fatal("expected non-empty forwarded X-Delegated-Session header")
	}
	verifiedForwardedCtx, err := internalapi.VerifyUserContext(capturedAICtxHeader, signingKey, now)
	if err != nil {
		t.Fatalf("forwarded X-User-Context failed verification: %v", err)
	}
	if verifiedForwardedCtx.Channel != "in_app" || verifiedForwardedCtx.UserID != schoolA.UserID || verifiedForwardedCtx.SessionID == "" {
		t.Fatalf("unexpected forwarded UserContext: %+v", verifiedForwardedCtx)
	}
	if capturedAIBody["message"] != "How much do I owe for Term 1?" {
		t.Fatalf("unexpected forwarded AI body: %+v", capturedAIBody)
	}
}

func TestCredentialSeparationAndProductionHTTPS(t *testing.T) {
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	var capturedAIToken, capturedAICtxHeader, capturedInternalHeader string

	aiServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAIToken = internalapi.ExtractServiceToken(r)
		capturedAICtxHeader = r.Header.Get(internalapi.HeaderUserContext)
		capturedInternalHeader = r.Header.Get(internalapi.HeaderInternalServiceToken)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"reply":"Secure AI response"}`))
	}))
	defer aiServer.Close()

	svc := &internalapi.Service{
		InternalServiceToken: "incoming-internal-token",
		AIServiceToken:       "outgoing-ai-service-token",
		ContextSigningKey:    "hmac-signing-key-separate",
		Environment:          "production",
		AIServiceBaseURL:     "http://plain-http-ai.internal/api/v1/ai",
		HTTPClient:           aiServer.Client(),
		Now:                  func() time.Time { return now },
	}

	ctx := context.Background()
	input := internalapi.UserContext{
		UserID:       "11111111-1111-4111-8111-111111111111",
		SchoolID:     "22222222-2222-4222-8222-222222222222",
		MembershipID: "33333333-3333-4333-8333-333333333333",
		Role:         "parent",
		Channel:      "in_app",
		SessionID:    "44444444-4444-4444-8444-444444444444",
	}

	// 1. In production, HTTP scheme must be rejected with INSECURE_AI_TRANSPORT
	_, err := svc.ForwardParentQuery(ctx, internalapi.AIParentQueryInput{
		UserID:       input.UserID,
		SchoolID:     input.SchoolID,
		MembershipID: input.MembershipID,
		Role:         input.Role,
		Channel:      input.Channel,
		SessionID:    input.SessionID,
		Message:      "Hello?",
	})
	var apiErr *contracts.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "INSECURE_AI_TRANSPORT" {
		t.Fatalf("expected INSECURE_AI_TRANSPORT error for plain HTTP in production, got: %v", err)
	}

	// 2. Point to HTTPS mock server
	svc.AIServiceBaseURL = aiServer.URL + "/api/v1/ai"
	svc.HTTPClient = aiServer.Client()

	reply, err := svc.ForwardParentQuery(ctx, internalapi.AIParentQueryInput{
		UserID:       input.UserID,
		SchoolID:     input.SchoolID,
		MembershipID: input.MembershipID,
		Role:         input.Role,
		Channel:      input.Channel,
		SessionID:    input.SessionID,
		Message:      "Hello?",
	})
	if err != nil {
		t.Fatalf("ForwardParentQuery failed with HTTPS: %v", err)
	}
	if reply != "Secure AI response" {
		t.Fatalf("unexpected reply: %q", reply)
	}

	// 3. Verify outbound auth token uses AIServiceToken via Authorization Bearer only (not X-Internal-Service-Token)
	if capturedAIToken != "outgoing-ai-service-token" {
		t.Fatalf("captured token = %q, want 'outgoing-ai-service-token'", capturedAIToken)
	}
	if capturedInternalHeader != "" {
		t.Fatalf("expected X-Internal-Service-Token header to be omitted on outbound AI request, got %q", capturedInternalHeader)
	}

	// 4. Verify context was signed by ContextSigningKey, NOT InternalServiceToken or AIServiceToken
	if _, err := internalapi.VerifyUserContext(capturedAICtxHeader, "incoming-internal-token", now); err == nil {
		t.Fatal("expected verification with InternalServiceToken to fail")
	}
	if _, err := internalapi.VerifyUserContext(capturedAICtxHeader, "outgoing-ai-service-token", now); err == nil {
		t.Fatal("expected verification with AIServiceToken to fail")
	}
	verified, err := internalapi.VerifyUserContext(capturedAICtxHeader, "hmac-signing-key-separate", now)
	if err != nil {
		t.Fatalf("verification with ContextSigningKey failed: %v", err)
	}
	if verified.UserID != input.UserID || verified.SchoolID != input.SchoolID {
		t.Fatalf("verified user context mismatch: %+v", verified)
	}

	// 5. Missing ContextSigningKey or AIServiceToken must fail closed instead of falling back to InternalServiceToken
	noSeparateSvc := &internalapi.Service{
		InternalServiceToken: "incoming-internal-token",
		AIServiceBaseURL:     aiServer.URL + "/api/v1/ai",
		HTTPClient:           aiServer.Client(),
	}
	if _, err := noSeparateSvc.ForwardParentQuery(ctx, internalapi.AIParentQueryInput{
		UserID: input.UserID, SchoolID: input.SchoolID, MembershipID: input.MembershipID,
		Role: input.Role, Channel: input.Channel, Message: "Hi",
	}); !errors.As(err, &apiErr) || apiErr.Code != "AI_SERVICE_NOT_CONFIGURED" {
		t.Fatalf("expected AI_SERVICE_NOT_CONFIGURED when AIServiceToken empty, got %v", err)
	}
}

func TestDeepRecursiveMetadataSanitization(t *testing.T) {
	deepMetadata := map[string]any{
		"request_id": "req-98765",
		"normal_str": "harmless_value",
		"author":     "Jane Doe",
		"pin":        "4321",
		"top_secret": "drop-me",
		"nested_obj": map[string]any{
			"safe_nested":  "visible",
			"bearer_token": "drop-nested-bearer",
			"sub_obj": map[string]any{
				"password":    "super-secret-pwd",
				"api_key":     "key-12345",
				"deep_safe":   42,
				"passkey":     "fido2-cred",
				"credentials": map[string]any{"raw": "hidden"},
			},
		},
		"slice_of_items": []any{
			map[string]any{
				"item_name": "book",
				"otp_code":  "999888",
			},
			map[string]any{
				"signature": "hmac-sig-123",
				"approved":  true,
			},
		},
	}

	sanitized := internalapi.SanitizeMetadata(deepMetadata)
	sanitizedBytes, err := json.Marshal(sanitized)
	if err != nil {
		t.Fatalf("marshal sanitized: %v", err)
	}
	sanitizedStr := string(sanitizedBytes)

	// Must preserve safe fields including "author"
	for _, safeVal := range []string{"req-98765", "harmless_value", "author", "Jane Doe", "visible", "42", "book", "approved"} {
		if !strings.Contains(sanitizedStr, safeVal) {
			t.Errorf("expected sanitized metadata to contain safe field %q, got: %s", safeVal, sanitizedStr)
		}
	}

	// Must strip sensitive fields at all depths including "pin"
	for _, sensitiveVal := range []string{
		"4321",
		"drop-me",
		"drop-nested-bearer",
		"super-secret-pwd",
		"key-12345",
		"fido2-cred",
		"hidden",
		"999888",
		"hmac-sig-123",
		"bearer_token",
		"password",
		"api_key",
		"passkey",
		"credentials",
		"otp_code",
		"signature",
	} {
		if strings.Contains(sanitizedStr, sensitiveVal) {
			t.Errorf("expected sanitized metadata to strip sensitive value %q, found in: %s", sensitiveVal, sanitizedStr)
		}
	}

	db := testenv.New(t, true)
	school := db.SeedSchool(t, "01")
	ctx := context.Background()
	now := time.Date(2026, 5, 12, 11, 0, 0, 0, time.UTC)

	svc := &internalapi.Service{
		DB:                   contracts.TenantTxFunc(db.WithTenantTx),
		InternalServiceToken: "secret-token",
		Now:                  func() time.Time { return now },
	}

	uctx := internalapi.UserContext{
		UserID:       school.UserID,
		SchoolID:     school.ID,
		MembershipID: school.MembershipID,
		Role:         "parent",
		Channel:      "in_app",
		Exp:          now.Add(1 * time.Hour).Unix(),
	}
	p := contracts.Principal{
		UserID:       school.UserID,
		SchoolID:     school.ID,
		MembershipID: school.MembershipID,
		Role:         "parent",
	}

	logID, err := svc.RecordAIAuditLog(ctx, uctx, p, internalapi.AIAuditLogInput{
		Feature:       "parent_query",
		Intent:        "check_grades",
		EndpointsRead: []string{"/api/v1/internal/students/1/marks"},
		ActionTaken:   "return_summary",
		Metadata:      deepMetadata,
	})
	if err != nil {
		t.Fatalf("RecordAIAuditLog: %v", err)
	}
	if logID == "" {
		t.Fatal("expected non-empty logID")
	}

	var storedMeta string
	err = db.WithTenantTx(ctx, school.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT metadata::text FROM ai_action_logs WHERE id = $1`, logID).Scan(&storedMeta)
	})
	if err != nil {
		t.Fatalf("query ai_action_logs: %v", err)
	}

	// Must preserve safe fields
	for _, safeVal := range []string{"req-98765", "harmless_value", "visible", "deep_safe", "book", "approved"} {
		if !strings.Contains(storedMeta, safeVal) {
			t.Errorf("expected stored metadata to contain safe field %q, got: %s", safeVal, storedMeta)
		}
	}

	// Must strip sensitive fields at all depths
	for _, sensitiveVal := range []string{
		"drop-me",
		"drop-nested-bearer",
		"super-secret-pwd",
		"key-12345",
		"fido2-cred",
		"hidden",
		"999888",
		"hmac-sig-123",
		"bearer_token",
		"password",
		"api_key",
		"passkey",
		"credentials",
		"otp_code",
		"signature",
	} {
		if strings.Contains(storedMeta, sensitiveVal) {
			t.Errorf("expected stored metadata to strip sensitive value %q, found in: %s", sensitiveVal, storedMeta)
		}
	}
}

func TestInternalAPISecurityHardeningIntegration(t *testing.T) {
	db := testenv.New(t, true)
	schoolA := db.SeedSchool(t, "01")
	schoolB := db.SeedSchool(t, "02")
	ctx := context.Background()
	now := time.Date(2026, 5, 13, 10, 0, 0, 0, time.UTC)

	aiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"reply":"OK"}`))
	}))
	defer aiServer.Close()

	tenantDB := contracts.TenantTxFunc(db.WithTenantTx)
	billingSvc := &billing.Service{
		DB:        tenantDB,
		SystemDB:  db.WithTenantTx,
		Audit:     billing.NewPostgresAuditLogger(),
		Notifier:  &notifications.Service{DB: tenantDB},
		Daraja:    &stubDaraja{},
		PollQueue: stubPollQueue{},
		Now:       func() time.Time { return now },
	}
	svc := &internalapi.Service{
		DB:                       tenantDB,
		Billing:                  billingSvc,
		Academics:                &stubAcademics{},
		InternalServiceToken:     strings.Repeat("i", 32),
		AIServiceToken:           strings.Repeat("a", 32),
		ContextSigningKey:        strings.Repeat("c", 32),
		Environment:              "test",
		AIServiceBaseURL:         aiServer.URL + "/api/v1/ai",
		PortalBaseURL:            "https://portal.ikonex.test",
		AllowInsecureAITransport: true,
		HTTPClient:               aiServer.Client(),
		Now:                      func() time.Time { return now },
	}

	parentA := contracts.Principal{
		UserID:       schoolA.UserID,
		SchoolID:     schoolA.ID,
		MembershipID: schoolA.MembershipID,
		Role:         "parent",
	}
	expiredSessID := "92010000-0000-4000-8000-000000000001"
	activeSessID := "92010000-0000-4000-8000-000000000002"
	otherUserID := "92010000-0000-4000-8000-000000000003"
	otherUserSessID := "92010000-0000-4000-8000-000000000004"
	schoolBSessID := "92010000-0000-4000-8000-000000000005"
	inactiveStudentID := "92010000-0000-4000-8000-000000000006"

	if _, err := db.Admin.Exec(ctx, `INSERT INTO users (id, phone_number, full_name, is_active) VALUES ($1, '+254788000111', 'Other Parent', TRUE)`, otherUserID); err != nil {
		t.Fatalf("insert other user: %v", err)
	}
	if err := db.WithTenantTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO students (id, school_id, admission_number, full_name, dob, gender, current_class_id, status)
			VALUES ($1, $2, 'INACT-001', 'Inactive Student', '2012-01-01', 'female', $3, 'withdrawn')`,
			inactiveStudentID, schoolA.ID, schoolA.ClassID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO student_guardians (school_id, student_id, user_id, relationship, is_fee_payer)
			VALUES ($1, $2, $3, 'father', TRUE)`,
			schoolA.ID, inactiveStudentID, schoolA.UserID,
		); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO chat_sessions (id, school_id, channel, state, guardian_user_id, access_token_hash, verified_at, expires_at)
			VALUES
				($1, $2, 'in_app', 'VERIFIED', $3, $4, $5, $6),
				($7, $2, 'in_app', 'VERIFIED', $3, $8, $9, $10),
				($11, $2, 'in_app', 'VERIFIED', $12, $13, $9, $10)`,
			expiredSessID, schoolA.ID, schoolA.UserID, internalapi.HashDelegatedToken("tok-exp"), now.Add(-2*time.Hour), now.Add(-1*time.Hour),
			activeSessID, internalapi.HashDelegatedToken("tok-act"), now, now.Add(1*time.Hour),
			otherUserSessID, otherUserID, internalapi.HashDelegatedToken("tok-other"),
		)
		return err
	}); err != nil {
		t.Fatalf("seed school A hardening fixtures: %v", err)
	}
	if err := db.WithTenantTx(ctx, schoolB.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO chat_sessions (id, school_id, channel, state, guardian_user_id, access_token_hash, verified_at, expires_at)
			VALUES ($1, $2, 'in_app', 'VERIFIED', $3, $4, $5, $6)`,
			schoolBSessID, schoolB.ID, schoolB.UserID, internalapi.HashDelegatedToken("tok-b"), now, now.Add(1*time.Hour),
		)
		return err
	}); err != nil {
		t.Fatalf("seed school B session: %v", err)
	}

	uctxActive := internalapi.UserContext{
		UserID:       schoolA.UserID,
		SchoolID:     schoolA.ID,
		MembershipID: schoolA.MembershipID,
		Role:         "parent",
		Channel:      "in_app",
		SessionID:    activeSessID,
		Exp:          now.Add(1 * time.Hour).Unix(),
	}

	// 1. Nil metadata persists as {} (not JSON null) and satisfies CHECK (jsonb_typeof(metadata) = 'object')
	nilLogID, err := svc.RecordAIAuditLog(ctx, uctxActive, parentA, internalapi.AIAuditLogInput{
		Feature:       strings.Repeat("f", 50), // exact 50-char boundary
		Intent:        strings.Repeat("i", 50), // exact 50-char boundary
		EndpointsRead: []string{"/api/v1/internal/school-profile?token=secret123"},
		ActionTaken:   "ok pin=1234",
		Metadata:      nil,
	})
	if err != nil {
		t.Fatalf("RecordAIAuditLog with nil metadata & 50-char labels: %v", err)
	}
	var storedMeta, storedEndpoints, storedAction string
	if err := db.WithTenantTx(ctx, schoolA.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT metadata::text, endpoints_read::text, action_taken FROM ai_action_logs WHERE id = $1`, nilLogID).Scan(&storedMeta, &storedEndpoints, &storedAction)
	}); err != nil {
		t.Fatalf("query nil metadata log: %v", err)
	}
	if storedMeta != "{}" {
		t.Fatalf("expected nil metadata to persist as {}, got %s", storedMeta)
	}
	if strings.Contains(storedEndpoints, "secret123") || strings.Contains(storedAction, "1234") {
		t.Fatalf("expected secrets scrubbed from endpoints/action, got endpoints=%s action=%s", storedEndpoints, storedAction)
	}

	// 2. 51-char feature or intent must be rejected with 422
	var apiErr *contracts.APIError
	if _, err := svc.RecordAIAuditLog(ctx, uctxActive, parentA, internalapi.AIAuditLogInput{
		Feature: strings.Repeat("f", 51),
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for 51-char feature, got %v", err)
	}
	if _, err := svc.RecordAIAuditLog(ctx, uctxActive, parentA, internalapi.AIAuditLogInput{
		Feature: "ok",
		Intent:  strings.Repeat("i", 51),
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for 51-char intent, got %v", err)
	}

	// 3. Audit log referencing another user's session must be rejected with 403
	if _, err := svc.RecordAIAuditLog(ctx, uctxActive, parentA, internalapi.AIAuditLogInput{
		SessionID: otherUserSessID,
		Feature:   "parent_chat",
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched/other user session_id in audit log, got %v", err)
	}

	// 4. Inactive student must be omitted from children and rejected with 404 on student endpoints
	children, err := svc.GetParentChildren(ctx, uctxActive, parentA, schoolA.UserID)
	if err != nil {
		t.Fatalf("GetParentChildren: %v", err)
	}
	for _, c := range children {
		if c.StudentID == inactiveStudentID {
			t.Fatalf("inactive student %s must not be exposed in parent children", inactiveStudentID)
		}
	}
	if _, err := svc.GetInternalStudentFeeBalance(ctx, uctxActive, parentA, inactiveStudentID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for inactive student fee-balance, got %v", err)
	}
	if _, err := svc.GetInternalAttendanceSummary(ctx, uctxActive, parentA, inactiveStudentID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for inactive student attendance, got %v", err)
	}
	if _, err := svc.GetInternalMarksSummary(ctx, uctxActive, parentA, inactiveStudentID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for inactive student marks, got %v", err)
	}

	// 5. Non-fee-payer guardian (is_fee_payer=FALSE) must be rejected with 403 on fee-balance
	if _, err := db.Admin.Exec(ctx, `UPDATE student_guardians SET is_fee_payer = FALSE WHERE school_id = $1 AND student_id = $2 AND user_id = $3`, schoolA.ID, schoolA.StudentID, schoolA.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetInternalStudentFeeBalance(ctx, uctxActive, parentA, schoolA.StudentID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 for non-fee-payer guardian fee-balance, got %v", err)
	}
	if _, err := db.Admin.Exec(ctx, `UPDATE student_guardians SET is_fee_payer = TRUE WHERE school_id = $1 AND student_id = $2 AND user_id = $3`, schoolA.ID, schoolA.StudentID, schoolA.UserID); err != nil {
		t.Fatal(err)
	}

	// 6. In-app chat proxy session ownership, expiry, and role checks
	if _, err := svc.HandleChatProxy(ctx, parentA, internalapi.ChatMessageInput{SessionID: expiredSessID, Message: "hi"}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || apiErr.Code != "SESSION_EXPIRED" {
		t.Fatalf("expected 401 SESSION_EXPIRED for expired in-app session, got %v", err)
	}
	if _, err := svc.HandleChatProxy(ctx, parentA, internalapi.ChatMessageInput{SessionID: otherUserSessID, Message: "hi"}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 SESSION_NOT_FOUND for another user's session, got %v", err)
	}
	if _, err := svc.HandleChatProxy(ctx, parentA, internalapi.ChatMessageInput{SessionID: schoolBSessID, Message: "hi"}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 SESSION_NOT_FOUND for another school's session, got %v", err)
	}
	nonParent := parentA
	nonParent.Role = "teacher"
	if _, err := svc.HandleChatProxy(ctx, nonParent, internalapi.ChatMessageInput{Message: "hi"}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 FORBIDDEN for non-parent role, got %v", err)
	}
}
