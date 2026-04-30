package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

func createWorkbookBytes(t *testing.T, title string) []byte {
	t.Helper()
	f := excelize.NewFile()
	defer f.Close()

	if err := f.SetCellValue("Sheet1", "A1", title); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCellValue("Sheet1", "B2", 42); err != nil {
		t.Fatal(err)
	}

	var buffer bytes.Buffer
	if _, err := f.WriteTo(&buffer); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestHomePageServedOnEncodeGet(t *testing.T) {
	handler := NewHandler()
	req := httptest.NewRequest(http.MethodGet, "/encode", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("expected html response, got %q", got)
	}
	if !strings.Contains(rec.Body.String(), "Spreadsheet LLM Encoder") {
		t.Fatalf("expected page title in html")
	}
}

func TestEncodeSingleUpload(t *testing.T) {
	handler := NewHandler()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "single.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(createWorkbookBytes(t, "single")); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("k", "2"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/encode", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("expected json response, got %q", got)
	}

	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["file_name"] != "single.xlsx" {
		t.Fatalf("expected original filename, got %v", payload["file_name"])
	}
	if _, ok := payload["sheets"]; !ok {
		t.Fatalf("expected sheets in response payload: %v", payload)
	}
}

func TestEncodeMultipleUploadsReturnsZip(t *testing.T) {
	handler := NewHandler()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, name := range []string{"first.xlsx", "second.xlsx"} {
		part, err := writer.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(createWorkbookBytes(t, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/encode", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/zip") {
		t.Fatalf("expected zip response, got %q", got)
	}

	reader, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(reader.File) != 2 {
		t.Fatalf("expected 2 files in zip, got %d", len(reader.File))
	}
	for _, file := range reader.File {
		if filepath.Ext(file.Name) != ".json" {
			t.Fatalf("expected json file in zip, got %s", file.Name)
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(content, []byte(`"sheets"`)) {
			t.Fatalf("expected encoded payload in %s", file.Name)
		}
	}
}

func TestCreateJobAndDownload(t *testing.T) {
	handler := NewHandler()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "tracked.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(createWorkbookBytes(t, "tracked")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/jobs", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}

	var created jobState
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" {
		t.Fatalf("expected job id")
	}

	var status jobState
	deadline := time.Now().Add(4 * time.Second)
	for {
		statusReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+created.ID, nil)
		statusRec := httptest.NewRecorder()
		handler.ServeHTTP(statusRec, statusReq)
		if statusRec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", statusRec.Code)
		}
		if err := json.Unmarshal(statusRec.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if status.Status == "complete" {
			break
		}
		if status.Status == "failed" {
			t.Fatalf("job failed: %s", status.Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not complete in time: %+v", status)
		}
		time.Sleep(25 * time.Millisecond)
	}

	if status.DownloadURL == "" {
		t.Fatalf("expected download url on completed job")
	}
	downloadReq := httptest.NewRequest(http.MethodGet, status.DownloadURL, nil)
	downloadRec := httptest.NewRecorder()
	handler.ServeHTTP(downloadRec, downloadReq)

	if downloadRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", downloadRec.Code, downloadRec.Body.String())
	}
	if got := downloadRec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("expected json download, got %q", got)
	}
	if !bytes.Contains(downloadRec.Body.Bytes(), []byte(`"file_name": "tracked.xlsx"`)) {
		t.Fatalf("expected original filename in downloaded payload")
	}
}
