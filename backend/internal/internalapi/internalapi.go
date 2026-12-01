package internalapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
	"github.com/jackc/pgx/v5"
)

// AIParentQueryInput is the delegated parent query envelope forwarded to the AI service.
type AIParentQueryInput struct {
	UserID         string    `json:"user_id"`
	SchoolID       string    `json:"school_id"`
	MembershipID   string    `json:"membership_id"`
	Role           string    `json:"role"`
	Channel        string    `json:"channel"`
	SessionID      string    `json:"session_id"`
	StudentID      string    `json:"student_id"`
	ExpiresAt      time.Time `json:"expires_at"`
	Message        string    `json:"message"`
	DelegatedToken string    `json:"-"`
}

// AIForwarder forwards verified parent queries to the external AI service.
type AIForwarder interface {
	ForwardParentQuery(ctx context.Context, input AIParentQueryInput) (string, error)
}

type AttendanceSummary struct {
	StudentID       string `json:"student_id"`
	TermID          string `json:"term_id,omitempty"`
	PresentDays     int    `json:"present_days"`
	AbsentDays      int    `json:"absent_days"`
	LateDays        int    `json:"late_days"`
	TotalRecorded   int    `json:"total_recorded"`
	LastRollCallDay string `json:"last_roll_call_day,omitempty"`
}

type SubjectMarkSummary struct {
	Subject          string `json:"subject"`
	PerformanceLevel string `json:"performance_level"`
	TeacherComments  string `json:"teacher_comments,omitempty"`
}

type MarksSummary struct {
	StudentID     string               `json:"student_id"`
	TermID        string               `json:"term_id,omitempty"`
	Released      bool                 `json:"released"`
	ReleaseStatus string               `json:"release_status,omitempty"`
	PortalURL     string               `json:"portal_url,omitempty"`
	Subjects      []SubjectMarkSummary `json:"subjects"`
}

// AcademicsReader is the consumer-side interface for Ema's academics service.
type AcademicsReader interface {
	GetStudentAttendanceSummary(ctx context.Context, schoolID, studentID string) (AttendanceSummary, error)
	GetStudentMarksSummary(ctx context.Context, schoolID, studentID string) (MarksSummary, error)
}

// AcademicsTermReader is an optional extension implemented by AcademicsAdapter
// to support explicit term_id queries without breaking simpler AcademicsReader mocks.
type AcademicsTermReader interface {
	AcademicsReader
	GetStudentMarksSummaryForTerm(ctx context.Context, schoolID, studentID, termID string) (MarksSummary, error)
}

type SchoolProfile struct {
	SchoolID     string  `json:"school_id"`
	Code         string  `json:"code"`
	Name         string  `json:"name"`
	County       *string `json:"county,omitempty"`
	ContactPhone *string `json:"contact_phone,omitempty"`
	ContactEmail *string `json:"contact_email,omitempty"`
	OfficeHours  *string `json:"office_hours,omitempty"`
}

type ParentChild struct {
	StudentID       string `json:"student_id"`
	AdmissionNumber string `json:"admission_number"`
	FullName        string `json:"full_name"`
	GradeName       string `json:"grade_name,omitempty"`
	StreamName      string `json:"stream_name,omitempty"`
	Relationship    string `json:"relationship"`
}

type AIAuditLogInput struct {
	SessionID     string         `json:"session_id"`
	Feature       string         `json:"feature"`
	Intent        string         `json:"intent"`
	EndpointsRead []string       `json:"endpoints_read"`
	ActionTaken   string         `json:"action_taken"`
	Metadata      map[string]any `json:"metadata"`
}

type ChatMessageInput struct {
	StudentID string `json:"student_id"`
	SessionID string `json:"session_id"`
	Message   string `json:"message"`
}

type ChatMessageResponse struct {
	Reply     string `json:"reply"`
	Channel   string `json:"channel"`
	SessionID string `json:"session_id,omitempty"`
}

// Service implements the Internal AI API gateway and outbound AI service client.
type Service struct {
	DB                       contracts.TenantDB
	Billing                  *billing.Service
	Academics                AcademicsReader
	InternalServiceToken     string
	AIServiceToken           string
	ContextSigningKey        string
	Environment              string
	AIServiceBaseURL         string
	PortalBaseURL            string
	AllowInsecureAITransport bool
	HTTPClient               *http.Client
	ContextTTL               time.Duration
	Now                      func() time.Time
}

// Validate checks mandatory gateway dependencies, credential separation, and
// outbound transport security at server startup.
func (s *Service) Validate() error {
	if s == nil {
		return errors.New("internalapi: service is nil")
	}
	if s.DB == nil {
		return errors.New("internalapi: tenant DB is required")
	}
	if s.Academics == nil {
		return errors.New("internalapi: academics reader is required")
	}
	if s.Billing == nil {
		return errors.New("internalapi: billing service is required")
	}
	internalTok := strings.TrimSpace(s.InternalServiceToken)
	aiTok := strings.TrimSpace(s.AIServiceToken)
	signKey := strings.TrimSpace(s.ContextSigningKey)
	if internalTok == "" {
		return errors.New("internalapi: INTERNAL_SERVICE_TOKEN is required")
	}
	if aiTok == "" {
		return errors.New("internalapi: AI_SERVICE_TOKEN is required")
	}
	if signKey == "" {
		return errors.New("internalapi: CONTEXT_SIGNING_KEY is required")
	}
	if internalTok == aiTok {
		return errors.New("internalapi: INTERNAL_SERVICE_TOKEN and AI_SERVICE_TOKEN must be distinct")
	}
	if internalTok == signKey {
		return errors.New("internalapi: INTERNAL_SERVICE_TOKEN and CONTEXT_SIGNING_KEY must be distinct")
	}
	if aiTok == signKey {
		return errors.New("internalapi: AI_SERVICE_TOKEN and CONTEXT_SIGNING_KEY must be distinct")
	}
	if err := validateAITransportURL(s.aiBaseURL(), s.Environment, s.AllowInsecureAITransport); err != nil {
		return err
	}
	if err := validatePortalURL(s.portalBaseURL(), s.Environment); err != nil {
		return err
	}
	return nil
}

func isStrictProductionEnv(env string) bool {
	norm := strings.ToLower(strings.TrimSpace(env))
	return norm == "production" || norm == "prod" || norm == "staging"
}

func validateAITransportURL(raw, env string, allowInsecure bool) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return contracts.Fail(http.StatusInternalServerError, "AI_SERVICE_NOT_CONFIGURED", "AI service base URL is not configured.")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return contracts.Fail(http.StatusInternalServerError, "AI_SERVICE_NOT_CONFIGURED", "AI service base URL is invalid.")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return nil
	case "http":
		if isStrictProductionEnv(env) {
			return contracts.Fail(http.StatusBadGateway, "INSECURE_AI_TRANSPORT", "AI service URL must use HTTPS in production environment.")
		}
		if !allowInsecure {
			return contracts.Fail(http.StatusBadGateway, "INSECURE_AI_TRANSPORT", "Insecure HTTP AI transport requires explicit non-production configuration.")
		}
		return nil
	default:
		return contracts.Fail(http.StatusInternalServerError, "AI_SERVICE_NOT_CONFIGURED", "AI service base URL must use HTTPS.")
	}
}

func validatePortalURL(raw, env string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("internalapi: portal base URL is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return errors.New("internalapi: portal base URL is invalid")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if isStrictProductionEnv(env) && scheme != "https" {
		return errors.New("internalapi: portal base URL must use HTTPS in production and staging")
	}
	if scheme != "https" && scheme != "http" {
		return errors.New("internalapi: portal base URL must use HTTP or HTTPS")
	}
	return nil
}

func (s *Service) signingKey() string {
	if s != nil {
		return strings.TrimSpace(s.ContextSigningKey)
	}
	return ""
}

func (s *Service) aiServiceToken() string {
	if s != nil {
		return strings.TrimSpace(s.AIServiceToken)
	}
	return ""
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) contextTTL() time.Duration {
	if s != nil && s.ContextTTL > 0 {
		return s.ContextTTL
	}
	return 5 * time.Minute
}

func (s *Service) httpClient() *http.Client {
	base := http.DefaultClient
	if s != nil && s.HTTPClient != nil {
		base = s.HTTPClient
	}
	copied := *base
	if copied.Timeout <= 0 {
		copied.Timeout = 15 * time.Second
	}
	copied.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &copied
}

func (s *Service) aiBaseURL() string {
	if s != nil && strings.TrimSpace(s.AIServiceBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(s.AIServiceBaseURL), "/")
	}
	return ""
}

func (s *Service) portalBaseURL() string {
	if s != nil && strings.TrimSpace(s.PortalBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(s.PortalBaseURL), "/")
	}
	return "https://portal.ikonex.ac.ke"
}

func generateDelegatedSessionToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// AuthenticateInternalRequest validates the internal service credential (Authorization: Bearer
// or X-Internal-Service-Token), HMAC-signed X-User-Context, and X-Delegated-Session, then
// verifies active membership (matching role) and active chat_sessions delegation inside the tenant DB.
func (s *Service) AuthenticateInternalRequest(r *http.Request) (UserContext, contracts.Principal, error) {
	if s == nil || s.DB == nil {
		return UserContext{}, contracts.Principal{}, contracts.Fail(http.StatusInternalServerError, "INTERNAL_ERROR", "The request could not be completed.")
	}
	internalTok := strings.TrimSpace(s.InternalServiceToken)
	signKey := s.signingKey()
	if internalTok == "" || signKey == "" || internalTok == signKey {
		return UserContext{}, contracts.Principal{}, contracts.Fail(http.StatusInternalServerError, "INTERNAL_ERROR", "Gateway credentials are not properly configured.")
	}
	if err := VerifyServiceToken(ExtractServiceToken(r), internalTok); err != nil {
		return UserContext{}, contracts.Principal{}, err
	}
	now := s.now()
	uctx, err := VerifyUserContext(r.Header.Get(HeaderUserContext), signKey, now)
	if err != nil {
		return UserContext{}, contracts.Principal{}, err
	}

	p := contracts.Principal{
		UserID:       uctx.UserID,
		SchoolID:     uctx.SchoolID,
		MembershipID: uctx.MembershipID,
		Role:         strings.ToLower(strings.TrimSpace(uctx.Role)),
	}
	delegatedRaw := strings.TrimSpace(r.Header.Get(HeaderDelegatedSession))
	if delegatedRaw == "" {
		return UserContext{}, contracts.Principal{}, contracts.Fail(http.StatusUnauthorized, "MISSING_DELEGATED_SESSION", "X-Delegated-Session header is required for chat sessions.")
	}

	err = s.DB.WithTenantTx(r.Context(), p, func(tx pgx.Tx) error {
		var activeMembership bool
		if err := tx.QueryRow(r.Context(), `
			SELECT EXISTS(
				SELECT 1 FROM memberships m
				JOIN users u ON u.id = m.user_id
				WHERE m.school_id = $1
				  AND m.id = $2
				  AND m.user_id = $3
				  AND LOWER(m.role) = $4
				  AND m.status = 'active'
				  AND u.is_active = TRUE
			)`,
			p.SchoolID, p.MembershipID, p.UserID, p.Role,
		).Scan(&activeMembership); err != nil {
			return err
		}
		if !activeMembership {
			return contracts.Fail(http.StatusForbidden, "FORBIDDEN", "User does not have an active membership in this school.")
		}

		tokenHash := HashDelegatedToken(delegatedRaw)
		var sessionValid bool
		if err := tx.QueryRow(r.Context(), `
			SELECT EXISTS(
				SELECT 1 FROM chat_sessions
				WHERE school_id = $1
				  AND id = $2
				  AND guardian_user_id = $3
				  AND channel = $4
				  AND access_token_hash = $5
				  AND state = 'VERIFIED'
				  AND expires_at > $6
			)`,
			p.SchoolID, uctx.SessionID, p.UserID, uctx.Channel, tokenHash, now,
		).Scan(&sessionValid); err != nil {
			return err
		}
		if !sessionValid {
			return contracts.Fail(http.StatusUnauthorized, "SESSION_EXPIRED", "Delegated session is not verified or has expired.")
		}
		return nil
	})
	if err != nil {
		return UserContext{}, contracts.Principal{}, err
	}

	return uctx, p, nil
}

func (s *Service) requireGuardianOwnsStudentTx(ctx context.Context, tx pgx.Tx, schoolID, guardianUserID, studentID string) error {
	if !contracts.ValidID(studentID) {
		return contracts.Fail(http.StatusBadRequest, "INVALID_STUDENT_ID", "A valid student ID is required.")
	}
	var studentExists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM students WHERE school_id = $1 AND id = $2 AND status = 'active')`, schoolID, studentID).Scan(&studentExists); err != nil {
		return err
	}
	if !studentExists {
		return contracts.Fail(http.StatusNotFound, "STUDENT_NOT_FOUND", "Student not found.")
	}
	var linked bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM student_guardians
			WHERE school_id = $1 AND student_id = $2 AND user_id = $3
		)`,
		schoolID, studentID, guardianUserID,
	).Scan(&linked); err != nil {
		return err
	}
	if !linked {
		return contracts.Fail(http.StatusForbidden, "FORBIDDEN", "Parent is not linked to the requested student.")
	}
	return nil
}

// recordMandatoryAIAuditTx inserts a sanitized audit record into ai_action_logs
// inside an active tenant transaction. Any failure aborts the enclosing operation
// (fail-closed mandatory audit guarantee).
func recordMandatoryAIAuditTx(
	ctx context.Context,
	tx pgx.Tx,
	uctx UserContext,
	p contracts.Principal,
	feature, intent string,
	endpoints []string,
	actionTaken string,
	metadata map[string]any,
) (string, error) {
	safeFeature, err := sanitizeAuditField("feature", feature, maxAIAuditFeatureLen, true)
	if err != nil {
		return "", err
	}
	safeIntent, err := sanitizeAuditField("intent", intent, maxAIAuditIntentLen, false)
	if err != nil {
		return "", err
	}
	safeAction, err := sanitizeAuditField("action_taken", actionTaken, maxAIAuditActionLen, false)
	if err != nil {
		return "", err
	}
	safeEndpoints := sanitizeAuditEndpoints(endpoints)
	endpointsJSON, err := json.Marshal(safeEndpoints)
	if err != nil {
		return "", contracts.Fail(http.StatusInternalServerError, "AUDIT_LOG_FAILED", "Unable to record mandatory AI audit log.")
	}
	safeMeta, err := SanitizeMetadataStrict(metadata)
	if err != nil {
		return "", err
	}
	metaJSON, err := json.Marshal(safeMeta)
	if err != nil {
		return "", contracts.Fail(http.StatusInternalServerError, "AUDIT_LOG_FAILED", "Unable to record mandatory AI audit log.")
	}

	var sessionPtr *string
	if sid := strings.TrimSpace(uctx.SessionID); sid != "" {
		sessionPtr = &sid
	}
	channel := strings.TrimSpace(uctx.Channel)
	if channel == "" {
		channel = "in_app"
	}

	var logID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO ai_action_logs (
			school_id, user_id, session_id, channel, feature, intent, endpoints_read, action_taken, metadata
		)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, NULLIF($8, ''), $9)
		RETURNING id`,
		p.SchoolID, p.UserID, sessionPtr, channel,
		safeFeature, safeIntent, endpointsJSON, safeAction, metaJSON,
	).Scan(&logID); err != nil {
		return "", contracts.Fail(http.StatusInternalServerError, "AUDIT_LOG_FAILED", "Mandatory AI audit log could not be persisted.")
	}
	return logID, nil
}

func (s *Service) recordMandatoryAIAudit(
	ctx context.Context,
	uctx UserContext,
	p contracts.Principal,
	feature, intent string,
	endpoints []string,
	actionTaken string,
	metadata map[string]any,
) error {
	if s == nil || s.DB == nil {
		return contracts.Fail(http.StatusInternalServerError, "AUDIT_LOG_FAILED", "Mandatory AI audit log could not be persisted.")
	}
	return s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		_, err := recordMandatoryAIAuditTx(ctx, tx, uctx, p, feature, intent, endpoints, actionTaken, metadata)
		return err
	})
}

func (s *Service) GetSchoolProfile(ctx context.Context, uctx UserContext, p contracts.Principal) (SchoolProfile, error) {
	var profile SchoolProfile
	err := s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT id, code, name, county
			FROM schools
			WHERE id = $1`,
			p.SchoolID,
		).Scan(&profile.SchoolID, &profile.Code, &profile.Name, &profile.County); errors.Is(err, pgx.ErrNoRows) {
			return contracts.Fail(http.StatusNotFound, "SCHOOL_NOT_FOUND", "School not found.")
		} else if err != nil {
			return err
		}

		// Optional school_profile table from migration 000002
		var hasProfileTable bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = 'school_profile'
			)`).Scan(&hasProfileTable); err == nil && hasProfileTable {
			_ = tx.QueryRow(ctx, `
				SELECT contact_phone, contact_email, office_hours
				FROM school_profile
				WHERE school_id = $1`,
				p.SchoolID,
			).Scan(&profile.ContactPhone, &profile.ContactEmail, &profile.OfficeHours)
		}
		_, err := recordMandatoryAIAuditTx(
			ctx, tx, uctx, p,
			"internal_read", "school_profile",
			[]string{"/api/v1/internal/school-profile"},
			"read_school_profile",
			map[string]any{"school_id": p.SchoolID},
		)
		return err
	})
	return profile, err
}

func (s *Service) GetParentChildren(ctx context.Context, uctx UserContext, p contracts.Principal, pathUserID string) ([]ParentChild, error) {
	if !contracts.ValidID(pathUserID) {
		return nil, contracts.Fail(http.StatusBadRequest, "INVALID_USER_ID", "A valid user_id is required.")
	}
	if pathUserID != p.UserID {
		return nil, contracts.Fail(http.StatusForbidden, "FORBIDDEN", "Parents may only query their own linked children.")
	}
	children := []ParentChild{}
	err := s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT s.id, s.admission_number, s.full_name,
			       COALESCE(g.name, ''), COALESCE(c.stream_name, ''), sg.relationship
			FROM student_guardians sg
			JOIN students s ON s.school_id = sg.school_id AND s.id = sg.student_id
			LEFT JOIN classes c ON c.school_id = s.school_id AND c.id = s.current_class_id
			LEFT JOIN grade_levels g ON g.school_id = c.school_id AND g.id = c.grade_level_id
			WHERE sg.school_id = $1 AND sg.user_id = $2 AND s.status = 'active'
			ORDER BY s.full_name ASC, s.id ASC`,
			p.SchoolID, p.UserID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var child ParentChild
			if err := rows.Scan(&child.StudentID, &child.AdmissionNumber, &child.FullName, &child.GradeName, &child.StreamName, &child.Relationship); err != nil {
				return err
			}
			children = append(children, child)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = recordMandatoryAIAuditTx(
			ctx, tx, uctx, p,
			"internal_read", "parent_children",
			[]string{"/api/v1/internal/parents/" + pathUserID + "/children"},
			"read_parent_children",
			map[string]any{"children_count": len(children)},
		)
		return err
	})
	return children, err
}

func (s *Service) GetInternalStudentFeeBalance(ctx context.Context, uctx UserContext, p contracts.Principal, studentID string) (billing.StudentFeeBalance, error) {
	if s.Billing == nil {
		return billing.StudentFeeBalance{}, contracts.Fail(http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "Billing service is not configured.")
	}
	var out billing.StudentFeeBalance
	err := s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		if err := s.requireGuardianOwnsStudentTx(ctx, tx, uctx.SchoolID, uctx.UserID, studentID); err != nil {
			return err
		}
		var err error
		// GetStudentFeeBalanceTx enforces student_guardians.is_fee_payer = TRUE
		// (ADR / API_CONTRACTS.md established policy).
		out, err = s.Billing.GetStudentFeeBalanceTx(ctx, tx, p, studentID)
		if err != nil {
			return err
		}
		_, err = recordMandatoryAIAuditTx(
			ctx, tx, uctx, p,
			"internal_read", "fee_balance",
			[]string{"/api/v1/internal/students/" + studentID + "/fee-balance"},
			"read_fee_balance",
			map[string]any{"student_id": studentID},
		)
		return err
	})
	return out, err
}

func (s *Service) GetInternalAttendanceSummary(ctx context.Context, uctx UserContext, p contracts.Principal, studentID string) (AttendanceSummary, error) {
	err := s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		return s.requireGuardianOwnsStudentTx(ctx, tx, uctx.SchoolID, uctx.UserID, studentID)
	})
	if err != nil {
		return AttendanceSummary{}, err
	}
	if s.Academics == nil {
		return AttendanceSummary{}, contracts.Fail(http.StatusServiceUnavailable, "ACADEMICS_UNAVAILABLE", "Academics service is not configured.")
	}
	summary, err := s.Academics.GetStudentAttendanceSummary(ctx, uctx.SchoolID, studentID)
	if err != nil {
		return AttendanceSummary{}, err
	}
	if err := s.recordMandatoryAIAudit(
		ctx, uctx, p,
		"internal_read", "attendance_summary",
		[]string{"/api/v1/internal/students/" + studentID + "/attendance-summary"},
		"read_attendance_summary",
		map[string]any{"student_id": studentID},
	); err != nil {
		return AttendanceSummary{}, err
	}
	return summary, nil
}

func (s *Service) GetInternalMarksSummary(ctx context.Context, uctx UserContext, p contracts.Principal, studentID string, termID ...string) (MarksSummary, error) {
	err := s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		return s.requireGuardianOwnsStudentTx(ctx, tx, uctx.SchoolID, uctx.UserID, studentID)
	})
	if err != nil {
		return MarksSummary{}, err
	}
	if s.Academics == nil {
		return MarksSummary{}, contracts.Fail(http.StatusServiceUnavailable, "ACADEMICS_UNAVAILABLE", "Academics service is not configured.")
	}

	var requestedTerm string
	if len(termID) > 0 {
		requestedTerm = strings.TrimSpace(termID[0])
	}
	var summary MarksSummary
	if requestedTerm != "" {
		if termReader, ok := s.Academics.(AcademicsTermReader); ok {
			summary, err = termReader.GetStudentMarksSummaryForTerm(ctx, uctx.SchoolID, studentID, requestedTerm)
		} else {
			summary, err = s.Academics.GetStudentMarksSummary(ctx, uctx.SchoolID, studentID)
		}
	} else {
		summary, err = s.Academics.GetStudentMarksSummary(ctx, uctx.SchoolID, studentID)
	}
	if err != nil {
		return MarksSummary{}, err
	}
	if summary.ReleaseStatus == "" {
		if summary.Released {
			summary.ReleaseStatus = ReleaseStatusReleased
		} else {
			summary.ReleaseStatus = ReleaseStatusUnreleased
		}
	}
	// Non-negotiable Rule 9: WhatsApp carries minimal facts only. Keep the
	// accurate release state so the assistant never states a false fact, but
	// suppress every subject mark and direct the parent to the app.
	if uctx.Channel == "whatsapp" {
		summary.Subjects = []SubjectMarkSummary{}
		summary.PortalURL = s.portalBaseURL() + "/parent/results"
	}
	if err := s.recordMandatoryAIAudit(
		ctx, uctx, p,
		"internal_read", "marks_summary",
		[]string{"/api/v1/internal/students/" + studentID + "/marks-summary"},
		"read_marks_summary",
		map[string]any{
			"student_id":     studentID,
			"released":       summary.Released,
			"release_status": summary.ReleaseStatus,
		},
	); err != nil {
		return MarksSummary{}, err
	}
	return summary, nil
}

func (s *Service) InitiateInternalSTKPush(ctx context.Context, uctx UserContext, p contracts.Principal, in billing.InitiateSTKPushInput) (billing.STKPushInitiated, error) {
	if s.Billing == nil {
		return billing.STKPushInitiated{}, contracts.Fail(http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "Billing service is not configured.")
	}
	if !strings.EqualFold(strings.TrimSpace(p.Role), "parent") {
		return billing.STKPushInitiated{}, contracts.Fail(http.StatusForbidden, "FORBIDDEN", "Only an active parent membership may initiate chat payments.")
	}
	parentConfirmed := in.ParentConfirmed != nil && *in.ParentConfirmed
	if err := s.recordMandatoryAIAudit(
		ctx, uctx, p,
		"internal_payment", "stk_push",
		[]string{"/api/v1/internal/payments/stk-push"},
		"stk_push_attempted",
		map[string]any{
			"student_id":       in.StudentID,
			"parent_confirmed": parentConfirmed,
		},
	); err != nil {
		return billing.STKPushInitiated{}, err
	}

	in.Source = "chat"
	res, err := s.Billing.InitiateSTKPush(ctx, p, in, true)
	if err != nil {
		errCode := "INTERNAL_ERROR"
		var apiErr *contracts.APIError
		if errors.As(err, &apiErr) && apiErr.Code != "" {
			errCode = apiErr.Code
		}
		_ = s.recordMandatoryAIAudit(
			ctx, uctx, p,
			"internal_payment", "stk_push",
			[]string{"/api/v1/internal/payments/stk-push"},
			"stk_push_failed",
			map[string]any{
				"student_id": in.StudentID,
				"error_code": errCode,
			},
		)
		return billing.STKPushInitiated{}, err
	}

	if err := s.recordMandatoryAIAudit(
		ctx, uctx, p,
		"internal_payment", "stk_push",
		[]string{"/api/v1/internal/payments/stk-push"},
		"stk_push_accepted",
		map[string]any{
			"student_id":     in.StudentID,
			"stk_request_id": res.STKRequestID,
			"status":         res.Status,
		},
	); err != nil {
		return billing.STKPushInitiated{}, err
	}
	return res, nil
}

func (s *Service) RecordAIAuditLog(ctx context.Context, uctx UserContext, p contracts.Principal, in AIAuditLogInput) (string, error) {
	if s == nil || s.DB == nil {
		return "", contracts.Fail(http.StatusInternalServerError, "INTERNAL_ERROR", "The request could not be completed.")
	}
	feature, err := sanitizeAuditField("feature", in.Feature, maxAIAuditFeatureLen, true)
	if err != nil {
		return "", err
	}
	intent, err := sanitizeAuditField("intent", in.Intent, maxAIAuditIntentLen, false)
	if err != nil {
		return "", err
	}
	actionTaken, err := sanitizeAuditField("action_taken", in.ActionTaken, maxAIAuditActionLen, false)
	if err != nil {
		return "", err
	}
	endpoints := sanitizeAuditEndpoints(in.EndpointsRead)
	endpointsJSON, err := json.Marshal(endpoints)
	if err != nil {
		return "", contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", "endpoints_read must be valid JSON.")
	}
	safeMeta, err := SanitizeMetadataStrict(in.Metadata)
	if err != nil {
		return "", err
	}
	metaJSON, err := json.Marshal(safeMeta)
	if err != nil {
		return "", contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", "metadata must be valid JSON.")
	}

	sessionID := strings.TrimSpace(in.SessionID)
	uctxSessionID := strings.TrimSpace(uctx.SessionID)
	if sessionID != "" && uctxSessionID != "" && sessionID != uctxSessionID {
		return "", contracts.Fail(http.StatusForbidden, "FORBIDDEN", "session_id must match the authenticated session.")
	}
	if sessionID == "" {
		sessionID = uctxSessionID
	}
	if sessionID != "" && !contracts.ValidID(sessionID) {
		return "", contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", "session_id must be a valid UUID.")
	}

	var logID string
	err = s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		var validSessionID *string
		if sessionID != "" {
			var sessionExists bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM chat_sessions
					WHERE school_id = $1
					  AND id = $2
					  AND guardian_user_id = $3
					  AND channel = $4
				)`,
				p.SchoolID, sessionID, p.UserID, uctx.Channel,
			).Scan(&sessionExists); err != nil {
				return err
			}
			if !sessionExists {
				return contracts.Fail(http.StatusForbidden, "FORBIDDEN", "session_id does not reference an owned chat session.")
			}
			validSessionID = &sessionID
		}
		return tx.QueryRow(ctx, `
			INSERT INTO ai_action_logs (
				school_id, user_id, session_id, channel, feature, intent, endpoints_read, action_taken, metadata
			)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, NULLIF($8, ''), $9)
			RETURNING id`,
			p.SchoolID, p.UserID, validSessionID, uctx.Channel,
			feature, intent, endpointsJSON, actionTaken, metaJSON,
		).Scan(&logID)
	})
	return logID, err
}

// ForwardParentQuery implements AIForwarder and powers the in-app chat proxy.
func (s *Service) ForwardParentQuery(ctx context.Context, input AIParentQueryInput) (string, error) {
	aiURL := s.aiBaseURL()
	if err := validateAITransportURL(aiURL, s.Environment, s.AllowInsecureAITransport); err != nil {
		return "", err
	}
	aiToken := s.aiServiceToken()
	if aiToken == "" {
		return "", contracts.Fail(http.StatusInternalServerError, "AI_SERVICE_NOT_CONFIGURED", "AI service authorization token is not configured.")
	}
	signKey := s.signingKey()
	if signKey == "" {
		return "", contracts.Fail(http.StatusInternalServerError, "MISSING_SIGNING_KEY", "Context signing key is not configured.")
	}
	internalTok := strings.TrimSpace(s.InternalServiceToken)
	if (internalTok != "" && (aiToken == internalTok || signKey == internalTok)) || aiToken == signKey {
		return "", contracts.Fail(http.StatusInternalServerError, "AI_SERVICE_NOT_CONFIGURED", "AI service credentials must be independent.")
	}

	now := s.now()
	exp := now.Add(s.contextTTL())
	if !input.ExpiresAt.IsZero() && input.ExpiresAt.Before(exp) {
		exp = input.ExpiresAt
	}
	signedCtx, err := SignUserContext(UserContext{
		UserID:       input.UserID,
		SchoolID:     input.SchoolID,
		MembershipID: input.MembershipID,
		Role:         input.Role,
		Channel:      input.Channel,
		SessionID:    input.SessionID,
		Exp:          exp.UTC().Unix(),
	}, signKey)
	if err != nil {
		return "", err
	}

	bodyPayload := map[string]any{
		"message":    input.Message,
		"student_id": input.StudentID,
		"channel":    input.Channel,
		"session_id": input.SessionID,
	}
	encoded, err := json.Marshal(bodyPayload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, aiURL+"/parent-query", bytes.NewReader(encoded))
	if err != nil {
		return "", contracts.Fail(http.StatusBadGateway, "AI_SERVICE_UNAVAILABLE", "Could not build AI assistant request.")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderAuthorization, "Bearer "+aiToken)
	req.Header.Set(HeaderUserContext, signedCtx)
	if strings.TrimSpace(input.DelegatedToken) != "" {
		req.Header.Set(HeaderDelegatedSession, strings.TrimSpace(input.DelegatedToken))
	}

	resp, err := s.httpClient().Do(req)
	if err != nil {
		return "", contracts.Fail(http.StatusBadGateway, "AI_SERVICE_UNAVAILABLE", "The AI assistant is temporarily unavailable.")
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil || resp.StatusCode != http.StatusOK {
		return "", contracts.Fail(http.StatusBadGateway, "AI_SERVICE_ERROR", "The AI assistant could not process your message.")
	}

	var envelope struct {
		Reply string `json:"reply"`
		Data  struct {
			Reply string `json:"reply"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBytes, &envelope); err != nil {
		return "", contracts.Fail(http.StatusBadGateway, "AI_SERVICE_ERROR", "Invalid AI assistant response.")
	}
	reply := strings.TrimSpace(envelope.Reply)
	if reply == "" {
		reply = strings.TrimSpace(envelope.Data.Reply)
	}
	if reply == "" {
		return "", contracts.Fail(http.StatusBadGateway, "AI_SERVICE_ERROR", "Empty AI assistant response.")
	}
	return reply, nil
}

const maxChatMessageLen = 4000

// HandleChatProxy serves POST /api/v1/chat/message for authenticated in-app parents.
func (s *Service) HandleChatProxy(ctx context.Context, p contracts.Principal, in ChatMessageInput) (ChatMessageResponse, error) {
	if s == nil || s.DB == nil {
		return ChatMessageResponse{}, contracts.Fail(http.StatusInternalServerError, "INTERNAL_ERROR", "The request could not be completed.")
	}
	if !contracts.ValidID(p.UserID) || !contracts.ValidID(p.SchoolID) || !contracts.ValidID(p.MembershipID) || strings.TrimSpace(p.Role) == "" {
		return ChatMessageResponse{}, contracts.Fail(http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication is required.")
	}
	if !strings.EqualFold(strings.TrimSpace(p.Role), "parent") {
		return ChatMessageResponse{}, contracts.Fail(http.StatusForbidden, "FORBIDDEN", "The parent assistant is only available to parent memberships.")
	}
	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		return ChatMessageResponse{}, contracts.Fail(http.StatusUnprocessableEntity, "EMPTY_CHAT_MESSAGE", "A non-empty message is required.")
	}
	if len(msg) > maxChatMessageLen {
		return ChatMessageResponse{}, contracts.Fail(http.StatusUnprocessableEntity, "CHAT_MESSAGE_TOO_LONG", fmt.Sprintf("Messages must be at most %d characters.", maxChatMessageLen))
	}
	if in.SessionID != "" && !contracts.ValidID(in.SessionID) {
		return ChatMessageResponse{}, contracts.Fail(http.StatusUnprocessableEntity, "INVALID_SESSION_ID", "session_id must be a valid UUID.")
	}

	now := s.now()
	expiresAt := now.Add(s.contextTTL())
	delegatedToken, err := generateDelegatedSessionToken()
	if err != nil {
		return ChatMessageResponse{}, err
	}
	tokenHash := HashDelegatedToken(delegatedToken)
	sessionID := strings.TrimSpace(in.SessionID)

	if err := s.DB.WithTenantTx(ctx, p, func(tx pgx.Tx) error {
		var activeParent bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM memberships m
				JOIN users u ON u.id = m.user_id
				WHERE m.school_id = $1
				  AND m.id = $2
				  AND m.user_id = $3
				  AND m.status = 'active'
				  AND LOWER(m.role) = 'parent'
				  AND u.is_active = TRUE
			)`,
			p.SchoolID, p.MembershipID, p.UserID,
		).Scan(&activeParent); err != nil {
			return err
		}
		if !activeParent {
			return contracts.Fail(http.StatusForbidden, "FORBIDDEN", "An active parent membership is required for the parent assistant.")
		}
		if in.StudentID != "" {
			if err := s.requireGuardianOwnsStudentTx(ctx, tx, p.SchoolID, p.UserID, in.StudentID); err != nil {
				return err
			}
		}
		var studentPtr *string
		if in.StudentID != "" {
			sid := in.StudentID
			studentPtr = &sid
		}
		if sessionID != "" {
			var existingState string
			var existingExpires *time.Time
			err := tx.QueryRow(ctx, `
				SELECT state, expires_at
				FROM chat_sessions
				WHERE school_id = $1
				  AND id = $2
				  AND guardian_user_id = $3
				  AND channel = 'in_app'
				FOR UPDATE`,
				p.SchoolID, sessionID, p.UserID,
			).Scan(&existingState, &existingExpires)
			if errors.Is(err, pgx.ErrNoRows) {
				return contracts.Fail(http.StatusNotFound, "SESSION_NOT_FOUND", "In-app chat session not found.")
			}
			if err != nil {
				return err
			}
			if existingState != "VERIFIED" || existingExpires == nil || !existingExpires.After(now) {
				return contracts.Fail(http.StatusUnauthorized, "SESSION_EXPIRED", "In-app chat session has expired.")
			}
			if _, err := tx.Exec(ctx, `
				UPDATE chat_sessions
				SET access_token_hash = $1,
				    verified_at = $2,
				    expires_at = $3,
				    student_id = COALESCE($4, student_id),
				    updated_at = NOW()
				WHERE school_id = $5
				  AND id = $6
				  AND guardian_user_id = $7
				  AND channel = 'in_app'`,
				tokenHash, now, expiresAt, studentPtr, p.SchoolID, sessionID, p.UserID,
			); err != nil {
				return err
			}
			return nil
		}
		return tx.QueryRow(ctx, `
			INSERT INTO chat_sessions (
				school_id, channel, student_id, guardian_user_id, state,
				access_token_hash, verified_at, expires_at
			)
			VALUES ($1, 'in_app', $2, $3, 'VERIFIED', $4, $5, $6)
			RETURNING id`,
			p.SchoolID, studentPtr, p.UserID, tokenHash, now, expiresAt,
		).Scan(&sessionID)
	}); err != nil {
		return ChatMessageResponse{}, err
	}

	uctx := UserContext{
		UserID:       p.UserID,
		SchoolID:     p.SchoolID,
		MembershipID: p.MembershipID,
		Role:         "parent",
		Channel:      "in_app",
		SessionID:    sessionID,
		Exp:          expiresAt.UTC().Unix(),
	}

	reply, err := s.ForwardParentQuery(ctx, AIParentQueryInput{
		UserID:         p.UserID,
		SchoolID:       p.SchoolID,
		MembershipID:   p.MembershipID,
		Role:           "parent",
		Channel:        "in_app",
		SessionID:      sessionID,
		StudentID:      in.StudentID,
		ExpiresAt:      expiresAt,
		Message:        msg,
		DelegatedToken: delegatedToken,
	})
	if err != nil {
		errCode := "AI_SERVICE_ERROR"
		var apiErr *contracts.APIError
		if errors.As(err, &apiErr) && apiErr.Code != "" {
			errCode = apiErr.Code
		}
		_ = s.recordMandatoryAIAudit(
			ctx, uctx, p,
			"parent_chat", "chat_message",
			[]string{"/api/v1/chat/message"},
			"failed",
			map[string]any{"message_chars": len(msg), "error_code": errCode},
		)
		return ChatMessageResponse{}, err
	}

	if err := s.recordMandatoryAIAudit(
		ctx, uctx, p,
		"parent_chat", "chat_message",
		[]string{"/api/v1/chat/message"},
		"replied",
		map[string]any{"message_chars": len(msg)},
	); err != nil {
		return ChatMessageResponse{}, err
	}
	return ChatMessageResponse{
		Reply:     reply,
		Channel:   "in_app",
		SessionID: sessionID,
	}, nil
}

// RegisterRoutes mounts all internal AI gateway routes and the in-app parent
// chat proxy on mux. Production callers should prefer RegisterRoutesWithMiddleware
// to attach authMiddleware.RequireAuth and authMiddleware.RequireTenant to
// POST /api/v1/chat/message.
func RegisterRoutes(mux *http.ServeMux, service *Service, identity contracts.Identity) {
	RegisterRoutesWithMiddleware(mux, service, identity, nil)
}

// RegisterRoutesWithMiddleware mounts all internal AI gateway routes and wraps
// the public parent chat endpoint (POST /api/v1/chat/message) with chatWrap
// (e.g. authMiddleware.RequireAuth + RequireTenant). Internal endpoints always
// enforce service-token + HMAC X-User-Context + X-Delegated-Session directly.
func RegisterRoutesWithMiddleware(mux *http.ServeMux, service *Service, identity contracts.Identity, chatWrap func(http.Handler) http.Handler) {
	if service == nil {
		service = &Service{}
	}
	mux.HandleFunc("GET /api/v1/internal/school-profile", func(w http.ResponseWriter, r *http.Request) {
		uctx, p, err := service.AuthenticateInternalRequest(r)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		profile, err := service.GetSchoolProfile(r.Context(), uctx, p)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusOK, profile, nil)
	})

	mux.HandleFunc("GET /api/v1/internal/parents/{user_id}/children", func(w http.ResponseWriter, r *http.Request) {
		uctx, p, err := service.AuthenticateInternalRequest(r)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		children, err := service.GetParentChildren(r.Context(), uctx, p, r.PathValue("user_id"))
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusOK, children, nil)
	})

	mux.HandleFunc("GET /api/v1/internal/students/{id}/fee-balance", func(w http.ResponseWriter, r *http.Request) {
		uctx, p, err := service.AuthenticateInternalRequest(r)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		balance, err := service.GetInternalStudentFeeBalance(r.Context(), uctx, p, r.PathValue("id"))
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusOK, balance, nil)
	})

	mux.HandleFunc("GET /api/v1/internal/students/{id}/attendance-summary", func(w http.ResponseWriter, r *http.Request) {
		uctx, p, err := service.AuthenticateInternalRequest(r)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		summary, err := service.GetInternalAttendanceSummary(r.Context(), uctx, p, r.PathValue("id"))
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusOK, summary, nil)
	})

	mux.HandleFunc("GET /api/v1/internal/students/{id}/marks-summary", func(w http.ResponseWriter, r *http.Request) {
		uctx, p, err := service.AuthenticateInternalRequest(r)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		summary, err := service.GetInternalMarksSummary(r.Context(), uctx, p, r.PathValue("id"), r.URL.Query().Get("term_id"))
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusOK, summary, nil)
	})

	mux.HandleFunc("POST /api/v1/internal/payments/stk-push", func(w http.ResponseWriter, r *http.Request) {
		uctx, p, err := service.AuthenticateInternalRequest(r)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		var input billing.InitiateSTKPushInput
		if err := contracts.Decode(w, r, &input); err != nil {
			contracts.WriteError(w, err)
			return
		}
		res, err := service.InitiateInternalSTKPush(r.Context(), uctx, p, input)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusAccepted, res, nil)
	})

	mux.HandleFunc("POST /api/v1/internal/ai/audit-log", func(w http.ResponseWriter, r *http.Request) {
		uctx, p, err := service.AuthenticateInternalRequest(r)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		var input AIAuditLogInput
		if err := contracts.Decode(w, r, &input); err != nil {
			contracts.WriteError(w, err)
			return
		}
		logID, err := service.RecordAIAuditLog(r.Context(), uctx, p, input)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusCreated, map[string]any{"id": logID}, nil)
	})

	var chatHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := contracts.RequireIdentity(r, identity)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		var input ChatMessageInput
		if err := contracts.Decode(w, r, &input); err != nil {
			contracts.WriteError(w, err)
			return
		}
		res, err := service.HandleChatProxy(r.Context(), p, input)
		if err != nil {
			contracts.WriteError(w, err)
			return
		}
		contracts.Success(w, http.StatusOK, res, nil)
	})
	if chatWrap != nil {
		chatHandler = chatWrap(chatHandler)
	}
	mux.Handle("POST /api/v1/chat/message", chatHandler)
}

var _ AIForwarder = (*Service)(nil)
