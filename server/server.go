package server

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go-spreadsheet-llm-encoder/encoder"
)

type jobStore struct {
	mu   sync.RWMutex
	jobs map[string]*jobState
}

type jobState struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	Percent     int       `json:"percent"`
	Stage       string    `json:"stage"`
	FileName    string    `json:"file_name,omitempty"`
	CurrentFile string    `json:"current_file,omitempty"`
	Error       string    `json:"error,omitempty"`
	DownloadURL string    `json:"download_url,omitempty"`
	OutputName  string    `json:"output_name,omitempty"`
	OutputType  string    `json:"output_type,omitempty"`
	CreatedAt   time.Time `json:"created_at"`

	ContentType  string `json:"-"`
	DownloadName string `json:"-"`
	Body         []byte `json:"-"`
}

var jobs = &jobStore{jobs: make(map[string]*jobState)}

func NewHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleHome)
	mux.HandleFunc("/encode", handleEncode)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/api/jobs", handleCreateJob)
	mux.HandleFunc("/api/jobs/", handleJobRoutes)
	return mux
}

func handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/encode" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, homePageHTML)
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func handleEncode(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		handleHome(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	files, k, vanilla, err := parseUploadRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	results, err := encodeUploads(files, k, vanilla, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if len(results) == 1 {
		writeSingleResult(w, results[0])
		return
	}
	writeZipResult(w, results)
}

func handleCreateJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	files, k, vanilla, err := parseUploadRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	id, err := newJobID()
	if err != nil {
		http.Error(w, "unable to create job", http.StatusInternalServerError)
		return
	}

	job := &jobState{
		ID:        id,
		Status:    "queued",
		Percent:   0,
		Stage:     "Queued",
		CreatedAt: time.Now().UTC(),
	}
	jobs.put(job)

	go runJob(job, files, k, vanilla)
	writeJSON(w, http.StatusAccepted, job)
}

func handleJobRoutes(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	path = strings.Trim(path, "/")
	if path == "" {
		http.NotFound(w, r)
		return
	}

	parts := strings.Split(path, "/")
	jobID := parts[0]
	job, ok := jobs.get(jobID)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, job)
		return
	}

	if len(parts) == 2 && parts[1] == "download" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if job.Status != "complete" || len(job.Body) == 0 {
			http.Error(w, "job output not ready", http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", job.ContentType)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", job.DownloadName))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(job.Body)
		return
	}

	http.NotFound(w, r)
}

func parseUploadRequest(r *http.Request) ([]*multipart.FileHeader, int, bool, error) {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		return nil, 0, false, fmt.Errorf("parse multipart form: %w", err)
	}

	files := uploadedFiles(r.MultipartForm)
	if len(files) == 0 {
		return nil, 0, false, fmt.Errorf("missing uploaded file field: file")
	}

	k := 2
	if raw := strings.TrimSpace(r.FormValue("k")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return nil, 0, false, fmt.Errorf("invalid k value")
		}
		k = parsed
	}
	return files, k, parseBool(r.FormValue("vanilla")), nil
}

func runJob(job *jobState, files []*multipart.FileHeader, k int, vanilla bool) {
	jobs.update(job.ID, func(state *jobState) {
		state.Status = "running"
		state.Percent = 2
		state.Stage = "Preparing upload"
	})

	results, err := encodeUploads(files, k, vanilla, func(fileIndex, totalFiles int, fileName string, update encoder.ProgressUpdate) {
		base := 0
		if totalFiles > 0 {
			base = int(float64(fileIndex) / float64(totalFiles) * 100)
		}
		weight := 100
		if totalFiles > 0 {
			weight = 100 / totalFiles
		}
		percent := base + int(float64(weight)*float64(update.Percent)/100.0)
		if percent > 99 {
			percent = 99
		}

		jobs.update(job.ID, func(state *jobState) {
			state.Status = "running"
			state.Percent = percent
			state.Stage = update.Stage
			state.CurrentFile = fileName
			state.FileName = fileName
		})
	})
	if err != nil {
		jobs.update(job.ID, func(state *jobState) {
			state.Status = "failed"
			state.Stage = "Failed"
			state.Error = err.Error()
		})
		return
	}

	var contentType string
	var downloadName string
	var body []byte
	if len(results) == 1 {
		contentType = results[0].ContentType
		downloadName = results[0].Name
		body = results[0].Body
	} else {
		contentType = "application/zip"
		downloadName = "encoded-files.zip"
		body, err = zipResults(results)
		if err != nil {
			jobs.update(job.ID, func(state *jobState) {
				state.Status = "failed"
				state.Stage = "Failed"
				state.Error = err.Error()
			})
			return
		}
	}

	jobs.update(job.ID, func(state *jobState) {
		state.Status = "complete"
		state.Percent = 100
		state.Stage = "Complete"
		state.DownloadName = downloadName
		state.ContentType = contentType
		state.Body = body
		state.DownloadURL = "/api/jobs/" + state.ID + "/download"
		state.OutputName = downloadName
		state.OutputType = outputTypeLabel(contentType)
		if len(files) == 1 {
			state.FileName = files[0].Filename
		}
	})
}

type encodedResult struct {
	Name        string
	ContentType string
	Body        []byte
}

func encodeUploads(headers []*multipart.FileHeader, k int, vanilla bool, progress func(fileIndex, totalFiles int, fileName string, update encoder.ProgressUpdate)) ([]encodedResult, error) {
	results := make([]encodedResult, 0, len(headers))
	for idx, header := range headers {
		result, err := encodeUpload(header, k, vanilla, func(update encoder.ProgressUpdate) {
			if progress != nil {
				progress(idx, len(headers), header.Filename, update)
			}
		})
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", header.Filename, err)
		}
		results = append(results, result)
	}
	return results, nil
}

func encodeUpload(header *multipart.FileHeader, k int, vanilla bool, progress func(encoder.ProgressUpdate)) (encodedResult, error) {
	src, err := header.Open()
	if err != nil {
		return encodedResult{}, err
	}
	defer src.Close()

	temp, err := os.CreateTemp("", "spreadsheet-llm-*.xlsx")
	if err != nil {
		return encodedResult{}, err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)

	if _, err := io.Copy(temp, src); err != nil {
		_ = temp.Close()
		return encodedResult{}, err
	}
	if err := temp.Close(); err != nil {
		return encodedResult{}, err
	}

	base := trimExt(header.Filename)
	if vanilla {
		payload, err := encoder.VanillaEncode(tempPath, "")
		if err != nil {
			return encodedResult{}, err
		}
		var body []byte
		for _, sheet := range payload {
			body = []byte(sheet)
			break
		}
		if progress != nil {
			progress(encoder.ProgressUpdate{Percent: 100, Stage: "Complete"})
		}
		return encodedResult{
			Name:        base + "_vanilla.txt",
			ContentType: "text/plain; charset=utf-8",
			Body:        body,
		}, nil
	}

	payload, err := encoder.SpreadsheetLLMEncodeWithProgress(tempPath, "", k, false, progress)
	if err != nil {
		return encodedResult{}, err
	}
	payload.FileName = header.Filename
	body, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return encodedResult{}, err
	}
	return encodedResult{
		Name:        base + "_spreadsheetllm.json",
		ContentType: "application/json",
		Body:        body,
	}, nil
}

func writeSingleResult(w http.ResponseWriter, result encodedResult) {
	w.Header().Set("Content-Type", result.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", result.Name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(result.Body)
}

func writeZipResult(w http.ResponseWriter, results []encodedResult) {
	body, err := zipResults(results)
	if err != nil {
		http.Error(w, fmt.Sprintf("build zip: %v", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="encoded-files.zip"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func zipResults(results []encodedResult) ([]byte, error) {
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	for _, result := range results {
		file, err := archive.Create(result.Name)
		if err != nil {
			return nil, err
		}
		if _, err := file.Write(result.Body); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func uploadedFiles(form *multipart.Form) []*multipart.FileHeader {
	if form == nil {
		return nil
	}
	var files []*multipart.FileHeader
	for field, headers := range form.File {
		if field == "file" || field == "files" {
			files = append(files, headers...)
		}
	}
	return files
}

func parseBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func trimExt(name string) string {
	ext := filepath.Ext(name)
	return name[:len(name)-len(ext)]
}

func outputTypeLabel(contentType string) string {
	switch {
	case strings.HasPrefix(contentType, "application/json"):
		return "JSON"
	case strings.HasPrefix(contentType, "text/plain"):
		return "Text"
	case strings.HasPrefix(contentType, "application/zip"):
		return "ZIP"
	default:
		return contentType
	}
}

func newJobID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *jobStore) put(job *jobState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[job.ID] = cloneJob(job)
}

func (s *jobStore) get(id string) (*jobState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	job, ok := s.jobs[id]
	if !ok {
		return nil, false
	}
	return cloneJob(job), true
}

func (s *jobStore) update(id string, fn func(*jobState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return
	}
	fn(job)
}

func cloneJob(job *jobState) *jobState {
	copyJob := *job
	if job.Body != nil {
		copyJob.Body = append([]byte(nil), job.Body...)
	}
	return &copyJob
}

const homePageHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Spreadsheet LLM Encoder</title>
  <style>
    body {
      margin: 0;
      padding: 24px;
      font-family: Arial, sans-serif;
      background: #f5f5f5;
      color: #222;
    }
    .container {
      max-width: 760px;
      margin: 0 auto;
      background: #fff;
      border: 1px solid #ccc;
      padding: 24px;
    }
    h1 {
      margin-top: 0;
      font-size: 24px;
    }
    p {
      line-height: 1.5;
    }
    .row {
      margin-bottom: 16px;
    }
    label {
      display: block;
      font-weight: bold;
      margin-bottom: 6px;
    }
    input[type="file"],
    input[type="number"],
    select,
    button {
      font: inherit;
    }
    input[type="number"],
    select {
      width: 100%;
      max-width: 320px;
      padding: 8px;
    }
    .files {
      margin: 8px 0 0;
      padding-left: 18px;
    }
    .actions {
      display: flex;
      gap: 8px;
      flex-wrap: wrap;
    }
    button {
      padding: 8px 14px;
      cursor: pointer;
    }
    .progress {
      height: 18px;
      background: #e5e5e5;
      border: 1px solid #bbb;
      margin-top: 8px;
    }
    .progress-bar {
      height: 100%;
      width: 0%;
      background: #4a89dc;
    }
    .status {
      margin-top: 12px;
      padding: 10px;
      border: 1px solid #ccc;
      background: #fafafa;
      white-space: pre-line;
    }
    .note {
      font-size: 14px;
      color: #555;
    }
    #downloadRow {
      margin-top: 12px;
    }
  </style>
</head>
<body>
  <div class="container">
    <h1>Spreadsheet LLM Encoder</h1>
    <p>Upload one or more Excel files, choose an output format, and download the encoded result.</p>
    <p class="note">Default output is JSON. Choose "Vanilla text" only if you specifically want a plain text file instead.</p>

    <div class="row">
      <label for="fileInput">Files</label>
      <input id="fileInput" type="file" accept=".xlsx,.xlsm,.xltx,.xltm" multiple>
      <ul class="files" id="fileList"></ul>
    </div>

    <div class="row">
      <label for="outputFormat">Output format</label>
      <select id="outputFormat">
        <option value="json" selected>SpreadsheetLLM JSON</option>
        <option value="text">Vanilla text</option>
      </select>
    </div>

    <div class="row">
      <label for="kValue">Anchor neighborhood (k)</label>
      <input id="kValue" type="number" min="0" value="2">
    </div>

    <div class="row actions">
      <button id="startButton" type="button">Encode</button>
      <button id="resetButton" type="button">Clear</button>
    </div>

    <div class="row">
      <div id="progressLabel">Waiting for files</div>
      <div class="progress"><div class="progress-bar" id="progressBar"></div></div>
      <div id="progressPercent">0%</div>
    </div>

    <div class="status" id="statusBox">Idle</div>

    <div id="downloadRow" hidden>
      <a id="downloadLink" href="#">Download result</a>
      <div class="note" id="downloadMeta"></div>
    </div>
  </div>

  <script>
    const state = {
      files: [],
      jobId: null,
      pollTimer: null
    };

    const els = {
      fileInput: document.getElementById('fileInput'),
      fileList: document.getElementById('fileList'),
      outputFormat: document.getElementById('outputFormat'),
      kValue: document.getElementById('kValue'),
      startButton: document.getElementById('startButton'),
      resetButton: document.getElementById('resetButton'),
      progressBar: document.getElementById('progressBar'),
      progressLabel: document.getElementById('progressLabel'),
      progressPercent: document.getElementById('progressPercent'),
      statusBox: document.getElementById('statusBox'),
      downloadRow: document.getElementById('downloadRow'),
      downloadLink: document.getElementById('downloadLink'),
      downloadMeta: document.getElementById('downloadMeta')
    };

    function renderFiles() {
      els.fileList.innerHTML = '';
      for (const file of state.files) {
        const li = document.createElement('li');
        li.textContent = file.name + ' (' + Math.max(1, Math.round(file.size / 1024)) + ' KB)';
        els.fileList.appendChild(li);
      }
    }

    function setStatus(text) {
      els.statusBox.textContent = text;
    }

    function setProgress(percent, label) {
      const safe = Math.max(0, Math.min(100, Number(percent) || 0));
      els.progressBar.style.width = safe + '%';
      els.progressPercent.textContent = safe + '%';
      els.progressLabel.textContent = label || 'Working';
    }

    function stopPolling() {
      if (state.pollTimer) {
        clearTimeout(state.pollTimer);
        state.pollTimer = null;
      }
    }

    async function pollJob(jobId) {
      try {
        const response = await fetch('/api/jobs/' + jobId);
        if (!response.ok) throw new Error('Could not fetch job status');
        const job = await response.json();
        const label = job.current_file ? job.stage + ' - ' + job.current_file : job.stage;
        setProgress(job.percent, label);

        if (job.status === 'complete') {
          stopPolling();
          els.startButton.disabled = false;
          els.downloadRow.hidden = false;
          els.downloadLink.href = job.download_url;
          els.downloadLink.textContent = 'Download ' + (job.output_type || 'result');
          els.downloadMeta.textContent = 'Output: ' + (job.output_name || '') + (job.output_type ? ' (' + job.output_type + ')' : '');
          setStatus('Complete\nOutput type: ' + (job.output_type || 'Unknown') + '\nFile: ' + (job.output_name || 'result'));
          return;
        }

        if (job.status === 'failed') {
          stopPolling();
          els.startButton.disabled = false;
          setStatus('Failed\n' + (job.error || 'The server could not encode this upload.'));
          return;
        }

        state.pollTimer = setTimeout(() => pollJob(jobId), 700);
      } catch (error) {
        stopPolling();
        els.startButton.disabled = false;
        setStatus('Connection error\n' + (error.message || 'Unable to reach the job API.'));
      }
    }

    async function startJob() {
      if (!state.files.length) {
        setStatus('No files selected');
        return;
      }

      stopPolling();
      els.startButton.disabled = true;
      els.downloadRow.hidden = true;
      setProgress(3, 'Uploading files');
      setStatus('Creating job');

      const form = new FormData();
      for (const file of state.files) {
        form.append(state.files.length > 1 ? 'files' : 'file', file);
      }
      form.append('k', els.kValue.value || '2');
      form.append('vanilla', String(els.outputFormat.value === 'text'));

      try {
        const response = await fetch('/api/jobs', { method: 'POST', body: form });
        if (!response.ok) throw new Error(await response.text());
        const job = await response.json();
        state.jobId = job.id;
        setStatus('Job started');
        pollJob(job.id);
      } catch (error) {
        els.startButton.disabled = false;
        setStatus('Upload failed\n' + (error.message || 'Could not create encoding job.'));
      }
    }

    function clearFiles() {
      stopPolling();
      state.files = [];
      state.jobId = null;
      els.fileInput.value = '';
      renderFiles();
      els.downloadRow.hidden = true;
      els.startButton.disabled = false;
      setProgress(0, 'Waiting for files');
      setStatus('Idle');
    }

    els.fileInput.addEventListener('change', (event) => {
      state.files = Array.from(event.target.files || []);
      renderFiles();
      if (state.files.length) {
        setStatus('Ready\nDefault output is JSON unless you switch the format selector.');
      }
    });

    els.startButton.addEventListener('click', startJob);
    els.resetButton.addEventListener('click', clearFiles);
  </script>
</body>
</html>`
