package encoder

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func createTestWorkbook(t *testing.T, path string) {
	t.Helper()
	f := excelize.NewFile()
	defer f.Close()

	_ = f.SetSheetName("Sheet1", "Sheet1")
	_, _ = f.NewSheet("Sheet2")

	boldStyle, err := f.NewStyle(&excelize.Style{
		Font: &excelize.Font{Bold: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	fillStyle, err := f.NewStyle(&excelize.Style{
		Fill: excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"FFFF00"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}

	must(f.SetCellValue("Sheet1", "A1", "Header 1"))
	must(f.SetCellValue("Sheet1", "B1", "Header 2"))
	must(f.SetCellStyle("Sheet1", "A1", "B1", boldStyle))
	must(f.SetCellValue("Sheet1", "A2", 100))
	must(f.SetCellValue("Sheet1", "B2", 200))
	must(f.SetCellValue("Sheet1", "A3", 150))
	must(f.SetCellValue("Sheet1", "B3", 250))
	must(f.SetCellValue("Sheet1", "D4", "Data"))
	must(f.SetCellValue("Sheet1", "E4", "More Data"))
	must(f.SetCellStyle("Sheet1", "D4", "E4", fillStyle))

	must(f.SetCellValue("Sheet2", "A1", "Hello"))
	must(f.SetCellValue("Sheet2", "B1", "World"))

	if err := f.SaveAs(path); err != nil {
		t.Fatal(err)
	}
}

func createHomogeneousWorkbook(t *testing.T, path string) {
	t.Helper()
	f := excelize.NewFile()
	defer f.Close()

	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}

	must(f.SetCellValue("Sheet1", "A1", "ID"))
	must(f.SetCellValue("Sheet1", "B1", "Value"))
	must(f.SetCellValue("Sheet1", "A2", 0))
	must(f.SetCellValue("Sheet1", "B2", 0))
	must(f.SetCellValue("Sheet1", "A3", 0))
	must(f.SetCellValue("Sheet1", "B3", 0))
	must(f.SetCellValue("Sheet1", "A4", "End"))
	must(f.SetCellValue("Sheet1", "B4", 5))

	if err := f.SaveAs(path); err != nil {
		t.Fatal(err)
	}
}

func TestVanillaEncode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.xlsx")
	createTestWorkbook(t, path)

	result, err := VanillaEncode(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result["Sheet1"]; !ok {
		t.Fatalf("expected Sheet1 in vanilla output")
	}
	if _, ok := result["Sheet2"]; !ok {
		t.Fatalf("expected Sheet2 in vanilla output")
	}
	if got := result["Sheet1"]; !strings.HasPrefix(got, "A1,Header 1|B1,Header 2") {
		t.Fatalf("unexpected Sheet1 vanilla prefix: %q", got)
	}
	if got := result["Sheet2"]; !strings.HasPrefix(got, "A1,Hello|B1,World") {
		t.Fatalf("unexpected Sheet2 vanilla prefix: %q", got)
	}
}

func TestFindBoundaryCandidates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.xlsx")
	createTestWorkbook(t, path)

	wb, err := openWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	defer wb.file.Close()

	sheet, err := wb.openSheet("Sheet1")
	if err != nil {
		t.Fatal(err)
	}
	rows, cols := findBoundaryCandidates(sheet)

	if !containsInt(rows, 4) {
		t.Fatalf("expected row boundary 4, got %v", rows)
	}
	if !containsInt(cols, 3) {
		t.Fatalf("expected col boundary 3, got %v", cols)
	}
}

func TestAggregateRegionsDFS(t *testing.T) {
	formatMap := map[string][]string{
		semanticKey("integer", "General"): []string{"A2", "B2", "A3", "B3"},
		semanticKey("text", "General"):    []string{"D4", "E4"},
	}
	aggregated := aggregateRegionsDFS(formatMap)

	if !containsString(aggregated[semanticKey("integer", "General")], "A2:B3") {
		t.Fatalf("expected A2:B3 in integer aggregation, got %v", aggregated)
	}
	if !containsString(aggregated[semanticKey("text", "General")], "D4:E4") {
		t.Fatalf("expected D4:E4 in text aggregation, got %v", aggregated)
	}
}

func TestSpreadsheetLLMEncodeRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.xlsx")
	createTestWorkbook(t, path)

	result, err := SpreadsheetLLMEncode(path, "", 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected result")
	}
	if _, ok := result.Sheets["Sheet1"]; !ok {
		t.Fatalf("expected Sheet1 in encoded sheets")
	}
}

func TestHomogeneousRowsSkipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "homog.xlsx")
	createHomogeneousWorkbook(t, path)

	result, err := SpreadsheetLLMEncode(path, "", 1, false)
	if err != nil {
		t.Fatal(err)
	}

	cells := result.Sheets["Sheet1"].Cells
	refs := make([]string, 0)
	for _, list := range cells {
		refs = append(refs, list...)
	}
	for _, ref := range refs {
		if strings.HasSuffix(ref, "2") || strings.HasSuffix(ref, "3") {
			t.Fatalf("expected homogeneous rows to be skipped, found ref %s in %v", ref, refs)
		}
	}
}

func containsInt(items []int, target int) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}
