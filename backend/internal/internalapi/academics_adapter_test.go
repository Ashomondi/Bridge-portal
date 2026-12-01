package internalapi_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/academics"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
)

const (
	acadSchoolA = "10000000-0000-4000-8000-000000000001"
	acadSchoolB = "10000000-0000-4000-8000-000000000002"
	acadYearA   = "20000000-0000-4000-8000-000000000001"
	acadTermA   = "30000000-0000-4000-8000-000000000001"
	acadGradeA  = "40000000-0000-4000-8000-000000000001"
	acadClassA  = "50000000-0000-4000-8000-000000000001"
	acadSubj1   = "60000000-0000-4000-8000-000000000001"
	acadSubj2   = "60000000-0000-4000-8000-000000000002"
	acadStudA   = "70000000-0000-4000-8000-000000000001"
	acadStudNoC = "70000000-0000-4000-8000-000000000002"
	acadTeachM  = "80000000-0000-4000-8000-000000000001"
	acadTeachU  = "90000000-0000-4000-8000-000000000001"
)

func seedAcademicsAdapterStore(t *testing.T, withCurrentTerm bool) (*academics.MemoryStore, *internalapi.AcademicsAdapter) {
	t.Helper()
	store := academics.NewMemoryStore()
	if withCurrentTerm {
		store.AddTerm(academics.Term{
			ID:             acadTermA,
			SchoolID:       acadSchoolA,
			AcademicYearID: acadYearA,
			Year:           2026,
			TermNumber:     1,
			StartDate:      time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
			EndDate:        time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC),
			IsCurrent:      true,
		})
	}
	store.AddClass(academics.Class{
		ID:           acadClassA,
		SchoolID:     acadSchoolA,
		GradeLevelID: acadGradeA,
		StreamName:   "Grade 8 North",
	})
	store.AddSubject(academics.Subject{
		ID:           acadSubj1,
		SchoolID:     acadSchoolA,
		GradeLevelID: acadGradeA,
		Code:         "MATH",
		Name:         "Mathematics",
		IsCompulsory: true,
	})
	store.AddSubject(academics.Subject{
		ID:           acadSubj2,
		SchoolID:     acadSchoolA,
		GradeLevelID: acadGradeA,
		Code:         "ENG",
		Name:         "English",
		IsCompulsory: true,
	})
	store.AddStudent(academics.Student{
		ID:              acadStudA,
		SchoolID:        acadSchoolA,
		AdmissionNumber: "ADM-100",
		FullName:        "Amina Wanjiku",
		CurrentClassID:  acadClassA,
	})
	store.AddStudent(academics.Student{
		ID:              acadStudNoC,
		SchoolID:        acadSchoolA,
		AdmissionNumber: "ADM-101",
		FullName:        "Unassigned Learner",
		CurrentClassID:  "",
	})
	store.Enrol(acadSchoolA, acadStudA, acadClassA)

	svc := academics.NewService(academics.Deps{Store: store})
	adapter, err := internalapi.NewAcademicsAdapter(svc, store)
	if err != nil {
		t.Fatalf("NewAcademicsAdapter: %v", err)
	}
	adapter.Now = func() time.Time { return time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC) }
	return store, adapter
}

func TestAcademicsAdapterAttendanceAndMarksLifecycle(t *testing.T) {
	ctx := context.Background()
	store, adapter := seedAcademicsAdapterStore(t, true)

	// 1. Attendance mapping preserves counts without fabricating data
	if _, err := store.UpsertAttendance(ctx, acadSchoolA, []academics.AttendanceRow{
		{StudentID: acadStudA, ClassID: acadClassA, TermID: acadTermA, AttendanceDate: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), Status: "present", Source: "manual_roll_call", RecordedBy: acadTeachU},
		{StudentID: acadStudA, ClassID: acadClassA, TermID: acadTermA, AttendanceDate: time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC), Status: "absent", Source: "manual_roll_call", RecordedBy: acadTeachU},
		{StudentID: acadStudA, ClassID: acadClassA, TermID: acadTermA, AttendanceDate: time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC), Status: "late", Source: "manual_roll_call", RecordedBy: acadTeachU},
	}); err != nil {
		t.Fatalf("UpsertAttendance: %v", err)
	}

	att, err := adapter.GetStudentAttendanceSummary(ctx, acadSchoolA, acadStudA)
	if err != nil {
		t.Fatalf("GetStudentAttendanceSummary: %v", err)
	}
	if att.StudentID != acadStudA || att.PresentDays != 1 || att.AbsentDays != 1 || att.LateDays != 1 || att.TotalRecorded != 3 {
		t.Fatalf("unexpected attendance mapping: %+v", att)
	}

	// 2. Unreleased / draft marks must NEVER leak raw marks or fabricate scores
	if _, err := store.UpsertMarks(ctx, acadSchoolA, []academics.Mark{
		{StudentID: acadStudA, ClassID: acadClassA, TermID: acadTermA, SubjectID: acadSubj1, Score: 88},
	}, acadTeachU); err != nil {
		t.Fatalf("UpsertMarks: %v", err)
	}
	unreleased, err := adapter.GetStudentMarksSummary(ctx, acadSchoolA, acadStudA)
	if err != nil {
		t.Fatalf("GetStudentMarksSummary (unreleased): %v", err)
	}
	if unreleased.Released || unreleased.ReleaseStatus != internalapi.ReleaseStatusUnreleased || len(unreleased.Subjects) != 0 {
		t.Fatalf("expected unreleased empty summary, got %+v", unreleased)
	}

	// 3. Released results return published snapshot marks sorted by subject name
	now := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	relID := "a0000000-0000-4000-8000-000000000001"
	if err := store.SaveResultRelease(ctx, acadSchoolA, academics.ResultRelease{
		ID:         relID,
		SchoolID:   acadSchoolA,
		ClassID:    acadClassA,
		TermID:     acadTermA,
		Status:     "released",
		ReleasedBy: acadTeachU,
		ReleasedAt: &now,
	}); err != nil {
		t.Fatalf("SaveResultRelease: %v", err)
	}
	if err := store.ReplaceSnapshots(ctx, acadSchoolA, relID, []academics.Snapshot{
		{StudentID: acadStudA, TermID: acadTermA, SubjectID: acadSubj1, Score: 88, CBCLevel: "EE", ReportComment: "Strong analytical work", PublishedAt: now},
		{StudentID: acadStudA, TermID: acadTermA, SubjectID: acadSubj2, Score: 72, CBCLevel: "ME", ReportComment: "Consistent progress", PublishedAt: now},
	}); err != nil {
		t.Fatalf("ReplaceSnapshots: %v", err)
	}

	released, err := adapter.GetStudentMarksSummary(ctx, acadSchoolA, acadStudA)
	if err != nil {
		t.Fatalf("GetStudentMarksSummary (released): %v", err)
	}
	if !released.Released || released.ReleaseStatus != internalapi.ReleaseStatusReleased || released.TermID != acadTermA {
		t.Fatalf("expected released summary, got %+v", released)
	}
	if len(released.Subjects) != 2 || released.Subjects[0].Subject != "English" || released.Subjects[1].Subject != "Mathematics" {
		t.Fatalf("expected sorted published subjects, got %+v", released.Subjects)
	}

	// 4. Reopened release keeps last published snapshot visible (AC-18)
	if err := store.SaveResultRelease(ctx, acadSchoolA, academics.ResultRelease{
		ID:         relID,
		SchoolID:   acadSchoolA,
		ClassID:    acadClassA,
		TermID:     acadTermA,
		Status:     "reopened",
		ReleasedBy: acadTeachU,
		ReleasedAt: &now,
		ReopenedBy: acadTeachU,
		ReopenedAt: &now,
	}); err != nil {
		t.Fatalf("SaveResultRelease (reopened): %v", err)
	}
	reopened, err := adapter.GetStudentMarksSummary(ctx, acadSchoolA, acadStudA)
	if err != nil {
		t.Fatalf("GetStudentMarksSummary (reopened): %v", err)
	}
	if !reopened.Released || reopened.ReleaseStatus != internalapi.ReleaseStatusReleased || len(reopened.Subjects) != 2 {
		t.Fatalf("expected reopened release to keep published snapshots visible, got %+v", reopened)
	}

	// 5. Cross-school student lookup is rejected with 404
	_, err = adapter.GetStudentMarksSummary(ctx, acadSchoolB, acadStudA)
	var apiErr *contracts.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-school student, got %v", err)
	}
	_, err = adapter.GetStudentAttendanceSummary(ctx, acadSchoolB, acadStudA)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-school attendance, got %v", err)
	}

	// 6. Student without class returns explicit unknown release status (not confirmed unreleased)
	unknownClass, err := adapter.GetStudentMarksSummary(ctx, acadSchoolA, acadStudNoC)
	if err != nil {
		t.Fatalf("GetStudentMarksSummary (no class): %v", err)
	}
	if unknownClass.Released || unknownClass.ReleaseStatus != internalapi.ReleaseStatusUnknown || len(unknownClass.Subjects) != 0 {
		t.Fatalf("expected unknown release status for unassigned student, got %+v", unknownClass)
	}
}

func TestAcademicsAdapterNoCurrentTermReturnsUnknown(t *testing.T) {
	_, adapter := seedAcademicsAdapterStore(t, false)
	summary, err := adapter.GetStudentMarksSummary(context.Background(), acadSchoolA, acadStudA)
	if err != nil {
		t.Fatalf("GetStudentMarksSummary (no term): %v", err)
	}
	if summary.Released || summary.ReleaseStatus != internalapi.ReleaseStatusUnknown || len(summary.Subjects) != 0 {
		t.Fatalf("expected ReleaseStatus=unknown when no current term exists, got %+v", summary)
	}
}
