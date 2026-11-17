package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func captureGradebook(t *testing.T, s *server) *excelize.File {
	t.Helper()
	original := http.DefaultTransport
	var data []byte
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.telegram.org" || !strings.HasSuffix(r.URL.Path, "/sendDocument") {
			t.Fatalf("unexpected outbound request: %s", r.URL.Host)
		}
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			t.Fatal(err)
		}
		defer r.MultipartForm.RemoveAll()
		file, _, err := r.FormFile("document")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		data, err = io.ReadAll(file)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})
	defer func() { http.DefaultTransport = original }()
	s.token = "synthetic-export:test"
	w := httptest.NewRecorder()
	s.exportGradebook(w, httptest.NewRequest("POST", "/api/export?subject_id=1&group_id=1", nil), 1001)
	if w.Code != 200 {
		t.Fatalf("export HTTP %d: %s", w.Code, w.Body.String())
	}
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func exportCell(t *testing.T, f *excelize.File, sheet, cell string) string {
	t.Helper()
	v, err := f.GetCellValue(sheet, cell, excelize.Options{RawCellValue: true})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestExportPrecisionAndBoundedFormulas(t *testing.T) {
	for _, tc := range []struct {
		name, weight string
		labs         int
		final        string
	}{
		{"ordinary", "1", 2, "5"},
		{"beyond_excel_precision", "0.500000000000000000001", 2, "4"},
		{"tiny_400", "1e-400", 2, "5"},
		{"tiny_3000", "1e-3000", 2, "5"},
		{"150_labs", "1", 150, "5"},
		{"255_labs", "1", 255, "5"},
		{"256_labs", "1", 256, "5"},
		{"mixed_range", "1e-400", 3, "4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx := notificationETAServer(t)
			notificationETAExec(t, s, ctx, "UPDATE users SET group_id=NULL WHERE id<>3001")
			notificationETAExec(t, s, ctx, "INSERT INTO labs(id,subject_id,group_id,number,name,weight) SELECT n,1,1,n,'Lab', $1::numeric FROM generate_series(1,$2::int) n", tc.weight, tc.labs)
			notificationETAExec(t, s, ctx, "INSERT INTO grades(student_id,lab_id,value) SELECT 3001,id,5 FROM labs")
			if tc.name == "beyond_excel_precision" {
				notificationETAExec(t, s, ctx, "UPDATE labs SET weight=0.499999999999999999999 WHERE id=2; UPDATE grades SET value=4 WHERE lab_id=1")
			}
			if tc.name == "mixed_range" {
				notificationETAExec(t, s, ctx, "UPDATE labs SET weight=1 WHERE id=3; UPDATE grades SET value=4 WHERE lab_id=3")
			}
			f := captureGradebook(t, s)
			avgCell, _ := excelize.CoordinatesToCellName(tc.labs+2, 2)
			finalCell, _ := excelize.CoordinatesToCellName(tc.labs+3, 2)
			if got := exportCell(t, f, "Ведомость", finalCell); got != tc.final {
				t.Fatalf("authoritative final %s want %s", got, tc.final)
			}
			// Compare the actual export to the same server snapshot, not float-based expectations.
			s.token = "synthetic-export:test"
			summaries := gradingSnapshot(t, s, 1001).Summaries
			if len(summaries) != 1 || summaries[0].Average == nil {
				t.Fatalf("summaries: %+v", summaries)
			}
			avg, err := strconv.ParseFloat(exportCell(t, f, "Ведомость", avgCell), 64)
			if err != nil || avg != *summaries[0].Average {
				t.Fatalf("server/export average mismatch: %v %v", avg, err)
			}
			if formula, _ := f.GetCellFormula("Ведомость", finalCell); formula != "" {
				t.Fatal("authoritative value must not depend on formula cache")
			}
			if !strings.Contains(exportCell(t, f, "Инструкция", "A3"), "15") || !strings.Contains(exportCell(t, f, "Инструкция", "A4"), "0") {
				t.Fatal("missing precision/range disclaimer")
			}
			var exact string
			if err := s.db.QueryRow(ctx, "SELECT weight::text FROM labs WHERE id=1").Scan(&exact); err != nil {
				t.Fatal(err)
			}
			if exportCell(t, f, "Веса", "B1") != exact {
				t.Fatal("exact weight text was lost")
			}
			if tc.name == "tiny_400" || tc.name == "tiny_3000" {
				if exportCell(t, f, "Веса", "B2") != "1" {
					t.Fatal("uniform tiny weights must normalize to 1")
				}
			}
			// All generated formulas use bounded ranges, never a per-lab argument list.
			for _, sheet := range f.GetSheetList() {
				rows, err := f.GetRows(sheet)
				if err != nil {
					t.Fatal(err)
				}
				for ri, row := range rows {
					for ci := range row {
						cell, _ := excelize.CoordinatesToCellName(ci+1, ri+1)
						formula, err := f.GetCellFormula(sheet, cell)
						if err != nil {
							t.Fatal(err)
						}
						if len(formula) > 1024 || strings.Count(formula, ",") > 12 {
							t.Fatalf("unbounded formula %s!%s: %d bytes", sheet, cell, len(formula))
						}
					}
				}
			}
			excelFinal, _ := excelize.CoordinatesToCellName(tc.labs+6, 2)
			got, err := f.CalcCellValue("Ведомость", excelFinal)
			if err != nil {
				t.Fatalf("editable formula: %v", err)
			}
			expected := tc.final
			if tc.name == "beyond_excel_precision" {
				expected = "5"
			} // Explicitly documented Excel limitation.
			if got != expected {
				t.Fatalf("Excel final %s want %s", got, expected)
			}
			// Editing a grade changes the user calculation, not the authoritative snapshot.
			if tc.name == "ordinary" {
				f.SetCellInt("Ведомость", "B2", 3)
				got, err = f.CalcCellValue("Ведомость", excelFinal)
				if err != nil || got != "4" {
					t.Fatalf("editable recalculation: %s %v", got, err)
				}
				if exportCell(t, f, "Ведомость", finalCell) != "5" {
					t.Fatal("server snapshot changed")
				}
			}
			// The serialized worksheet XML is valid, including 3000-digit text weights.
			buf, err := f.WriteToBuffer()
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := excelize.OpenReader(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			reopened.Close()
		})
	}
}

func TestExportMissingOptionalAndArchivedGrades(t *testing.T) {
	s, ctx := notificationETAServer(t)
	notificationETAExec(t, s, ctx, `UPDATE users SET group_id=NULL WHERE id<>3001;
	 INSERT INTO labs(id,subject_id,group_id,number,name,weight,required,archived) VALUES
	 (1,1,1,1,'Required',3,true,false),
	 (2,1,1,2,'Optional',1,false,false),
	 (3,1,1,3,'Archived',100,true,true);
	 INSERT INTO grades(student_id,lab_id,value) VALUES(3001,2,NULL),(3001,3,5);`)
	f := captureGradebook(t, s)
	if exportCell(t, f, "Ведомость", "D2") != "2" || exportCell(t, f, "Ведомость", "E2") != "Не все обязательные работы сданы" {
		t.Fatal("missing required/archived rules differ from server")
	}
	got, err := f.CalcCellValue("Ведомость", "G2")
	if err != nil || got != "2" {
		t.Fatalf("missing required average: %s %v", got, err)
	}
	f.SetCellInt("Ведомость", "B2", 5)
	got, err = f.CalcCellValue("Ведомость", "H2")
	if err != nil || got != "5" {
		t.Fatalf("blank optional excluded: %s %v", got, err)
	}
	f.SetCellInt("Ведомость", "C2", 2)
	got, err = f.CalcCellValue("Ведомость", "G2")
	if err != nil || got != "4.25" {
		t.Fatalf("graded optional included: %s %v", got, err)
	}
}

func TestExportNoLabs(t *testing.T) {
	s, _ := notificationETAServer(t)
	f := captureGradebook(t, s)
	if exportCell(t, f, "Ведомость", "B2") != "" || exportCell(t, f, "Ведомость", "C2") != "Нет данных" {
		t.Fatal("empty authoritative result")
	}
	got, err := f.CalcCellValue("Ведомость", "F2")
	if err != nil || got != "Нет данных" {
		t.Fatalf("empty formula result: %s %v", got, err)
	}
}

func TestExportRejectsExcelColumnOverflow(t *testing.T) {
	s, ctx := notificationETAServer(t)
	notificationETAExec(t, s, ctx, "INSERT INTO labs(subject_id,group_id,number,name) SELECT 1,1,n,'Lab' FROM generate_series(1,16378) n")
	original := http.DefaultTransport
	http.DefaultTransport = testTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("overflow must fail before sending")
		return nil, fmt.Errorf("unexpected send")
	})
	defer func() { http.DefaultTransport = original }()
	s.token = "synthetic-export:test"
	w := httptest.NewRecorder()
	s.exportGradebook(w, httptest.NewRequest("POST", "/api/export?subject_id=1&group_id=1", nil), 1001)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "16377") {
		t.Fatalf("overflow: %d %s", w.Code, w.Body.String())
	}
}
