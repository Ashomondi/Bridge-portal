package internalapi

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/academics"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
)

const (
	ReleaseStatusReleased   = "released"
	ReleaseStatusUnreleased = "unreleased"
	ReleaseStatusUnknown    = "unknown"
)

// AcademicsAdapter bridges internalapi.AcademicsReader to the real academics
// service and its tenant-scoped Store without fabricating marks or bypassing
// the result_releases / result_snapshots publication gate.
type AcademicsAdapter struct {
	Service *academics.Service
	Store   academics.Store
	Now     func() time.Time
}

// NewAcademicsAdapter constructs an AcademicsReader backed by the real
// academics service and store. Both service and store are required.
func NewAcademicsAdapter(svc *academics.Service, store academics.Store) (*AcademicsAdapter, error) {
	if svc == nil {
		return nil, errors.New("internalapi: academics service is required")
	}
	if store == nil {
		return nil, errors.New("internalapi: academics store is required")
	}
	return &AcademicsAdapter{
		Service: svc,
		Store:   store,
		Now:     time.Now,
	}, nil
}

func (a *AcademicsAdapter) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// GetStudentAttendanceSummary delegates to academics.Service and maps its
// AttendanceSummary into the internalapi wire type without fabricating counts.
func (a *AcademicsAdapter) GetStudentAttendanceSummary(ctx context.Context, schoolID, studentID string) (AttendanceSummary, error) {
	if a == nil || a.Service == nil {
		return AttendanceSummary{}, contracts.Fail(http.StatusServiceUnavailable, "ACADEMICS_UNAVAILABLE", "Academics service is not configured.")
	}
	if !contracts.ValidID(schoolID) || !contracts.ValidID(studentID) {
		return AttendanceSummary{}, contracts.Fail(http.StatusBadRequest, "INVALID_STUDENT_ID", "Valid school and student IDs are required.")
	}
	summary, err := a.Service.GetStudentAttendanceSummary(ctx, schoolID, studentID)
	if err != nil {
		return AttendanceSummary{}, translateAcademicsError(err)
	}
	return AttendanceSummary{
		StudentID:     studentID,
		PresentDays:   summary.Present,
		AbsentDays:    summary.Absent,
		LateDays:      summary.Late,
		TotalRecorded: summary.TotalDays,
	}, nil
}

// GetStudentMarksSummary resolves the school's canonical current term using
// Store.TermForDate (date-range match, then is_current=TRUE; never arbitrary
// latest-created), checks the authoritative result_releases state for the
// student's class and term, and reads only published result_snapshots.
//
// If the student has no assigned class or the school has no current term,
// release status cannot be established and ReleaseStatus="unknown" is returned
// without fabricating scores or falsely claiming unreleased.
func (a *AcademicsAdapter) GetStudentMarksSummary(ctx context.Context, schoolID, studentID string) (MarksSummary, error) {
	return a.GetStudentMarksSummaryForTerm(ctx, schoolID, studentID, "")
}

// GetStudentMarksSummaryForTerm resolves marks for an explicit termID (when
// provided) or the canonical current term (when termID is empty).
func (a *AcademicsAdapter) GetStudentMarksSummaryForTerm(ctx context.Context, schoolID, studentID, termID string) (MarksSummary, error) {
	if a == nil || a.Store == nil {
		return MarksSummary{}, contracts.Fail(http.StatusServiceUnavailable, "ACADEMICS_UNAVAILABLE", "Academics store is not configured.")
	}
	if !contracts.ValidID(schoolID) || !contracts.ValidID(studentID) {
		return MarksSummary{}, contracts.Fail(http.StatusBadRequest, "INVALID_STUDENT_ID", "Valid school and student IDs are required.")
	}
	termID = strings.TrimSpace(termID)
	if termID != "" && !contracts.ValidID(termID) {
		return MarksSummary{}, contracts.Fail(http.StatusBadRequest, "INVALID_TERM_ID", "A valid term_id UUID is required.")
	}

	out := MarksSummary{
		StudentID:     studentID,
		Released:      false,
		ReleaseStatus: ReleaseStatusUnknown,
		Subjects:      []SubjectMarkSummary{},
	}

	err := a.Store.WithTx(ctx, schoolID, func(tx academics.Store) error {
		student, err := tx.StudentByID(ctx, schoolID, studentID)
		if err != nil {
			return err
		}

		var term academics.Term
		if termID != "" {
			term, err = tx.TermByID(ctx, schoolID, termID)
			if err != nil {
				return err
			}
		} else {
			term, err = tx.TermForDate(ctx, schoolID, a.now())
			if errors.Is(err, academics.ErrNotFound) {
				// No canonical current term is configured for this date/school.
				// Return explicit unknown state rather than fabricating or guessing.
				out.ReleaseStatus = ReleaseStatusUnknown
				out.Released = false
				return nil
			}
			if err != nil {
				return err
			}
		}
		out.TermID = term.ID

		classID := strings.TrimSpace(student.CurrentClassID)
		if classID == "" {
			out.ReleaseStatus = ReleaseStatusUnknown
			out.Released = false
			return nil
		}

		release, err := tx.ResultRelease(ctx, schoolID, classID, term.ID)
		if errors.Is(err, academics.ErrNotFound) {
			out.ReleaseStatus = ReleaseStatusUnreleased
			out.Released = false
			return nil
		}
		if err != nil {
			return err
		}

		switch release.Status {
		case "released", "reopened", "rereleased":
			// Per AC-18, while reopened the last released snapshot remains visible
			// to parents until re-release.
			snapshots, err := tx.SnapshotsForStudentTerm(ctx, schoolID, studentID, term.ID)
			if err != nil {
				return err
			}
			if len(snapshots) == 0 {
				// Release exists for the class, but this student has no published snapshot.
				out.ReleaseStatus = ReleaseStatusUnknown
				out.Released = false
				return nil
			}
			subjects := make([]SubjectMarkSummary, 0, len(snapshots))
			for _, snap := range snapshots {
				subjectName := snap.SubjectID
				if subj, subjErr := tx.SubjectByID(ctx, schoolID, snap.SubjectID); subjErr == nil && strings.TrimSpace(subj.Name) != "" {
					subjectName = subj.Name
				}
				subjects = append(subjects, SubjectMarkSummary{
					Subject:          subjectName,
					PerformanceLevel: snap.CBCLevel,
					TeacherComments:  snap.ReportComment,
				})
			}
			sort.Slice(subjects, func(i, j int) bool {
				return subjects[i].Subject < subjects[j].Subject
			})
			out.Released = true
			out.ReleaseStatus = ReleaseStatusReleased
			out.Subjects = subjects
			return nil
		case "draft":
			out.Released = false
			out.ReleaseStatus = ReleaseStatusUnreleased
			return nil
		default:
			out.Released = false
			out.ReleaseStatus = ReleaseStatusUnknown
			return nil
		}
	})
	if err != nil {
		return MarksSummary{}, translateAcademicsError(err)
	}
	return out, nil
}

func translateAcademicsError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *contracts.APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	if errors.Is(err, academics.ErrNotFound) {
		return contracts.Fail(http.StatusNotFound, "NOT_FOUND", "Requested academic record was not found.")
	}
	var acadErr *academics.APIError
	if errors.As(err, &acadErr) {
		switch acadErr.Status {
		case http.StatusNotFound:
			return contracts.Fail(http.StatusNotFound, acadErr.Code, acadErr.Message)
		case http.StatusForbidden:
			return contracts.Fail(http.StatusForbidden, acadErr.Code, acadErr.Message)
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return contracts.Fail(acadErr.Status, acadErr.Code, acadErr.Message)
		default:
			return contracts.Fail(http.StatusBadGateway, "ACADEMICS_ERROR", "Unable to retrieve academic information.")
		}
	}
	return contracts.Fail(http.StatusBadGateway, "ACADEMICS_ERROR", "Unable to retrieve academic information.")
}

var _ AcademicsReader = (*AcademicsAdapter)(nil)
