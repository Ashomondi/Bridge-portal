package onboarding

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/database"
	"github.com/Ashomondi/ikonex-academy/backend/internal/middleware"
)

// TestStaffInviteApproval covers the staff onboarding path: invite creation,
// phone matching, staff membership creation, invite consumption and the
// guarantee that no student/enrolment is created (AC-BE-A03 staff half).
func TestStaffInviteApproval(t *testing.T) {
	dsn := testDatabaseDSN()
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to run the onboarding integration test")
	}

	db, err := database.Open(dsn, 5, 5)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	service := NewService(db.DB, database.NewAuditLogger(db.DB), nil, nil, 7, nil)
	schoolID, principalID, membershipID, _ := provisionSchoolForB3(t, db, service)

	suffix := time.Now().UnixNano()
	staffPhone := fmt.Sprintf("+2547%08d", suffix%100000000)
	otherPhone := fmt.Sprintf("+2547%08d", (suffix+7)%100000000)
	legacyPhone := fmt.Sprintf("+2547%08d", (suffix+13)%100000000)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM users WHERE phone_number IN ($1, $2, $3)`, staffPhone, otherPhone, legacyPhone)
	})

	principal := &middleware.Identity{UserID: principalID, SchoolID: schoolID, MembershipID: membershipID, Role: "principal"}

	invite := postJSON(t, service.handleCreateStaffInvite, map[string]string{
		"phone_number": staffPhone,
		"role":         "teacher",
		"valid_from":   time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		"valid_to":     time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}, principal)
	if invite.Code != http.StatusCreated {
		t.Fatalf("create staff invite status = %d, body = %s", invite.Code, invite.Body.String())
	}
	var inviteResponse struct {
		Data struct {
			InviteID string `json:"invite_id"`
			QRToken  string `json:"qr_token"`
		} `json:"data"`
	}
	decodeData(t, invite, &inviteResponse)
	if inviteResponse.Data.InviteID == "" || inviteResponse.Data.QRToken == "" {
		t.Fatalf("missing invite fields: %s", invite.Body.String())
	}

	// Submit using the matching phone.
	submission := postJSON(t, service.handleRegistrationSubmission, registrationRequest{
		QRToken:        inviteResponse.Data.QRToken,
		ApplicantName:  "Staff Teacher",
		ApplicantPhone: staffPhone,
		DocumentType:   "national_id",
	}, nil)
	if submission.Code != http.StatusCreated {
		t.Fatalf("staff registration status = %d, body = %s", submission.Code, submission.Body.String())
	}
	var submissionResponse struct {
		Data struct {
			SubmissionID string `json:"submission_id"`
		} `json:"data"`
	}
	decodeData(t, submission, &submissionResponse)

	approve := postJSON(t, service.handleVerifyRegistration, map[string]string{
		"action":                 "approve",
		"document_type_verified": "national_id",
		"notes":                  "Verified staff national ID in person",
	}, principal, "id", submissionResponse.Data.SubmissionID)
	if approve.Code != http.StatusOK {
		t.Fatalf("approve staff status = %d, body = %s", approve.Code, approve.Body.String())
	}

	if role := membershipRole(t, db, schoolID, staffPhone); role != "teacher" {
		t.Fatalf("staff membership role = %q, want teacher", role)
	}
	if status := inviteStatus(t, db, schoolID, inviteResponse.Data.InviteID); status != "used" {
		t.Fatalf("staff invite status = %q, want used", status)
	}
	if students := countRows(t, db, schoolID,
		`SELECT COUNT(*) FROM students s JOIN registration_submissions r ON r.matched_student_id = s.id
		  WHERE r.id = $1`, submissionResponse.Data.SubmissionID); students != 0 {
		t.Fatalf("staff approval created %d students, want 0", students)
	}
	if verifications := countRows(t, db, schoolID,
		`SELECT COUNT(*) FROM verification_records
		  WHERE submission_id = $1 AND student_id IS NULL`, submissionResponse.Data.SubmissionID); verifications != 1 {
		t.Fatalf("staff verification_records = %d, want 1 with NULL student_id", verifications)
	}

	// A second invite used with a different applicant phone must be rejected.
	secondInvite := postJSON(t, service.handleCreateStaffInvite, map[string]string{
		"phone_number": otherPhone,
		"role":         "nurse",
		"valid_from":   time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		"valid_to":     time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}, principal)
	if secondInvite.Code != http.StatusCreated {
		t.Fatalf("create second invite status = %d, body = %s", secondInvite.Code, secondInvite.Body.String())
	}
	var secondResponse struct {
		Data struct {
			InviteID string `json:"invite_id"`
			QRToken  string `json:"qr_token"`
		} `json:"data"`
	}
	decodeData(t, secondInvite, &secondResponse)

	mismatchSubmission := postJSON(t, service.handleRegistrationSubmission, registrationRequest{
		QRToken:        secondResponse.Data.QRToken,
		ApplicantName:  "Wrong Phone",
		ApplicantPhone: staffPhone,
		DocumentType:   "national_id",
	}, nil)
	if mismatchSubmission.Code != http.StatusCreated {
		t.Fatalf("mismatch registration status = %d, body = %s", mismatchSubmission.Code, mismatchSubmission.Body.String())
	}
	var mismatchResponse struct {
		Data struct {
			SubmissionID string `json:"submission_id"`
		} `json:"data"`
	}
	decodeData(t, mismatchSubmission, &mismatchResponse)

	mismatchApprove := postJSON(t, service.handleVerifyRegistration, map[string]string{
		"action":                 "approve",
		"document_type_verified": "national_id",
	}, principal, "id", mismatchResponse.Data.SubmissionID)
	if mismatchApprove.Code != http.StatusUnprocessableEntity {
		t.Fatalf("phone mismatch approve status = %d, want 422; body = %s", mismatchApprove.Code, mismatchApprove.Body.String())
	}
	if status := inviteStatus(t, db, schoolID, secondResponse.Data.InviteID); status != "pending" {
		t.Fatalf("mismatched invite status = %q, want pending", status)
	}

	// A used invite must not accept new submissions.
	reuse := postJSON(t, service.handleRegistrationSubmission, registrationRequest{
		QRToken:        inviteResponse.Data.QRToken,
		ApplicantName:  "Replay",
		ApplicantPhone: staffPhone,
		DocumentType:   "national_id",
	}, nil)
	if reuse.Code != http.StatusGone {
		t.Fatalf("reused invite status = %d, want 410; body = %s", reuse.Code, reuse.Body.String())
	}

	// A legacy/forged invite with a privileged role must be rejected at
	// consumption even though invite creation now blocks such roles.
	legacyToken, err := GenerateQRToken(schoolID)
	if err != nil {
		t.Fatalf("generate legacy token: %v", err)
	}
	if err := database.WithTenantTx(context.Background(), db.DB, schoolID, func(tx *sql.Tx) error {
		var legacyInviteID string
		return tx.QueryRow(
			`INSERT INTO staff_invites (school_id, phone_number, role, qr_token, valid_from, valid_to, status)
			 VALUES ($1, $2, 'principal', $3, $4, $5, 'pending')
			 RETURNING id::text`,
			schoolID, legacyPhone, legacyToken, time.Now().Add(-time.Hour), time.Now().Add(time.Hour)).Scan(&legacyInviteID)
	}); err != nil {
		t.Fatalf("insert legacy invite: %v", err)
	}

	legacySubmission := postJSON(t, service.handleRegistrationSubmission, registrationRequest{
		QRToken:        legacyToken,
		ApplicantName:  "Legacy Principal",
		ApplicantPhone: legacyPhone,
		DocumentType:   "national_id",
	}, nil)
	if legacySubmission.Code != http.StatusCreated {
		t.Fatalf("legacy registration status = %d, body = %s", legacySubmission.Code, legacySubmission.Body.String())
	}
	var legacyResponse struct {
		Data struct {
			SubmissionID string `json:"submission_id"`
		} `json:"data"`
	}
	decodeData(t, legacySubmission, &legacyResponse)

	legacyApprove := postJSON(t, service.handleVerifyRegistration, map[string]string{
		"action":                 "approve",
		"document_type_verified": "national_id",
	}, principal, "id", legacyResponse.Data.SubmissionID)
	if legacyApprove.Code != http.StatusUnprocessableEntity {
		t.Fatalf("privileged-role approve status = %d, want 422; body = %s", legacyApprove.Code, legacyApprove.Body.String())
	}
	if memberships := countRows(t, db, schoolID,
		`SELECT COUNT(*) FROM memberships m JOIN users u ON u.id = m.user_id
		  WHERE m.school_id = $1 AND u.phone_number = $2 AND m.role = 'principal'`,
		schoolID, legacyPhone); memberships != 0 {
		t.Fatalf("privileged role granted to legacy invite: %d principal memberships", memberships)
	}
}

func membershipRole(t *testing.T, db *database.DB, schoolID, phone string) string {
	t.Helper()
	var role string
	if err := database.WithTenantTx(context.Background(), db.DB, schoolID, func(tx *sql.Tx) error {
		return tx.QueryRow(
			`SELECT m.role FROM memberships m JOIN users u ON u.id = m.user_id
			  WHERE m.school_id = $1 AND u.phone_number = $2 AND m.status = 'active'`,
			schoolID, phone).Scan(&role)
	}); err != nil {
		t.Fatalf("load membership role: %v", err)
	}
	return role
}

func inviteStatus(t *testing.T, db *database.DB, schoolID, inviteID string) string {
	t.Helper()
	var status string
	if err := database.WithTenantTx(context.Background(), db.DB, schoolID, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT status FROM staff_invites WHERE id = $1 AND school_id = $2`, inviteID, schoolID).Scan(&status)
	}); err != nil {
		t.Fatalf("load invite status: %v", err)
	}
	return status
}
