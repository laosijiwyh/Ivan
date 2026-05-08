package main

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	statusQueued    = "queued"
	statusRunning   = "running"
	statusCompleted = "completed"
	sessionCookie   = "labtest_session"
	defaultUser     = "admin"
	defaultPassword = "admin123"
)

var categoryOrder = []string{
	"Cell Gap",
	"MCPD",
	"光学测试",
	"其他",
	"TFT单腔探针台",
	"TFT多腔探针台",
}

type TestItem struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	SampleNo    string    `json:"sample_no"`
	TestType    string    `json:"test_type"`
	Priority    int       `json:"priority"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
	Operator    string    `json:"operator"`
	Description string    `json:"description"`
}

type persistedData struct {
	NextID int64      `json:"next_id"`
	Items  []TestItem `json:"items"`
}

type categoryQueue struct {
	Name    string     `json:"name"`
	Running []TestItem `json:"running"`
	Queued  []TestItem `json:"queued"`
}

type statSummary struct {
	Label  string         `json:"label"`
	Counts map[string]int `json:"counts"`
	Total  int            `json:"total"`
}

type dashboardResponse struct {
	Categories []categoryQueue `json:"categories"`
	Stats      []statSummary   `json:"stats"`
}

type App struct {
	mu         sync.RWMutex
	items      []TestItem
	nextID     int64
	sessions   map[string]string
	clients    map[chan []byte]struct{}
	dataPath   string
	reportDir  string
	tmpl       *template.Template
	httpServer *http.Server
}

func main() {
	app, err := newApp()
	if err != nil {
		log.Fatalf("failed to initialize app: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.handleIndex)
	mux.HandleFunc("/login", app.handleLoginPage)
	mux.HandleFunc("/logout", app.handleLogout)
	mux.HandleFunc("/api/login", app.handleLogin)
	mux.HandleFunc("/api/dashboard", app.requireAuth(app.handleDashboard))
	mux.HandleFunc("/api/items", app.requireAuth(app.handleItems))
	mux.HandleFunc("/api/items/reorder", app.requireAuth(app.handleReorder))
	mux.HandleFunc("/api/items/", app.requireAuth(app.handleItemRoute))
	mux.HandleFunc("/api/events", app.requireAuth(app.handleEvents))
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.Dir("static"))))

	app.httpServer = &http.Server{
		Addr:              ":8080",
		Handler:           logRequest(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf("lab test system running at http://localhost%s", app.httpServer.Addr)
	if err := app.httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}

func newApp() (*App, error) {
	tmpl, err := template.ParseGlob(filepath.Join("templates", "*.html"))
	if err != nil {
		return nil, err
	}

	app := &App{
		nextID:    1,
		sessions:  make(map[string]string),
		clients:   make(map[chan []byte]struct{}),
		dataPath:  filepath.Join("data", "items.json"),
		reportDir: "reports",
		tmpl:      tmpl,
	}

	if err := os.MkdirAll(filepath.Dir(app.dataPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(app.reportDir, 0o755); err != nil {
		return nil, err
	}
	if err := app.load(); err != nil {
		return nil, err
	}

	return app, nil
}

func (a *App) load() error {
	data, err := os.ReadFile(a.dataPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	var payload persistedData
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}

	for i := range payload.Items {
		payload.Items[i].TestType = normalizeCategory(payload.Items[i].TestType)
		if payload.Items[i].Priority <= 0 {
			payload.Items[i].Priority = 1
		}
	}

	a.items = payload.Items
	if payload.NextID > 0 {
		a.nextID = payload.NextID
	}
	return nil
}

func (a *App) saveLocked() error {
	payload := persistedData{
		NextID: a.nextID,
		Items:  a.items,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(a.dataPath, data, 0o644)
}

func (a *App) snapshotLocked() dashboardResponse {
	categories := make([]categoryQueue, 0, len(categoryOrder))
	for _, category := range categoryOrder {
		entry := categoryQueue{
			Name:    category,
			Running: []TestItem{},
			Queued:  []TestItem{},
		}
		for _, item := range a.items {
			if item.TestType != category {
				continue
			}
			switch item.Status {
			case statusRunning:
				entry.Running = append(entry.Running, item)
			case statusQueued:
				entry.Queued = append(entry.Queued, item)
			}
		}
		sort.Slice(entry.Running, func(i, j int) bool { return entry.Running[i].Priority < entry.Running[j].Priority })
		sort.Slice(entry.Queued, func(i, j int) bool { return entry.Queued[i].Priority < entry.Queued[j].Priority })
		categories = append(categories, entry)
	}

	return dashboardResponse{
		Categories: categories,
		Stats: []statSummary{
			a.buildStatsLocked("周统计", time.Now().AddDate(0, 0, -7)),
			a.buildStatsLocked("月统计", time.Now().AddDate(0, -1, 0)),
			a.buildStatsLocked("年统计", time.Now().AddDate(-1, 0, 0)),
		},
	}
}

func (a *App) buildStatsLocked(label string, start time.Time) statSummary {
	counts := make(map[string]int, len(categoryOrder))
	for _, category := range categoryOrder {
		counts[category] = 0
	}

	total := 0
	for _, item := range a.items {
		if item.Status != statusCompleted || item.CompletedAt.IsZero() || item.CompletedAt.Before(start) {
			continue
		}
		counts[normalizeCategory(item.TestType)]++
		total++
	}

	return statSummary{
		Label:  label,
		Counts: counts,
		Total:  total,
	}
}

func (a *App) broadcastLocked() {
	payload, err := json.Marshal(a.snapshotLocked())
	if err != nil {
		return
	}
	for ch := range a.clients {
		select {
		case ch <- payload:
		default:
		}
	}
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.currentUser(r); !ok {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	a.renderTemplate(w, "index.html", nil)
}

func (a *App) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.currentUser(r); ok {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	a.renderTemplate(w, "login.html", nil)
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if req.Username != defaultUser || req.Password != defaultPassword {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	token, err := randomToken()
	if err != nil {
		http.Error(w, "failed to create session", http.StatusInternalServerError)
		return
	}

	a.mu.Lock()
	a.sessions[token] = req.Username
	a.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(sessionCookie)
	if err == nil {
		a.mu.Lock()
		delete(a.sessions, cookie.Value)
		a.mu.Unlock()
	}

	http.SetCookie(w, &http.Cookie{
		Name:   sessionCookie,
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (a *App) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")

	a.mu.RLock()
	resp := a.snapshotLocked()
	a.mu.RUnlock()

	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleItems(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Name        string `json:"name"`
		SampleNo    string `json:"sample_no"`
		TestType    string `json:"test_type"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	name := strings.TrimSpace(req.Name)
	sampleNo := strings.TrimSpace(req.SampleNo)
	if name == "" || sampleNo == "" {
		http.Error(w, "name and sample number are required", http.StatusBadRequest)
		return
	}

	user, _ := a.currentUser(r)
	testType := normalizeCategory(req.TestType)
	now := time.Now()

	a.mu.Lock()
	defer a.mu.Unlock()

	item := TestItem{
		ID:          a.nextID,
		Name:        name,
		SampleNo:    sampleNo,
		TestType:    testType,
		Priority:    a.nextPriorityLocked(testType, statusQueued),
		Status:      statusQueued,
		CreatedAt:   now,
		UpdatedAt:   now,
		Operator:    user,
		Description: strings.TrimSpace(req.Description),
	}

	a.nextID++
	a.items = append(a.items, item)
	if err := a.saveLocked(); err != nil {
		http.Error(w, "failed to save", http.StatusInternalServerError)
		return
	}

	resp := a.snapshotLocked()
	a.broadcastLocked()
	writeJSON(w, http.StatusCreated, resp)
}

func (a *App) handleReorder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		IDs      []int64 `json:"ids"`
		Status   string  `json:"status"`
		TestType string  `json:"test_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !isValidCategory(req.TestType) || (req.Status != statusQueued && req.Status != statusRunning) {
		http.Error(w, "invalid reorder request", http.StatusBadRequest)
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	for idx, id := range req.IDs {
		for i := range a.items {
			if a.items[i].ID == id && a.items[i].Status == req.Status && a.items[i].TestType == req.TestType {
				a.items[i].Priority = idx + 1
				a.items[i].UpdatedAt = time.Now()
			}
		}
	}

	a.normalizePrioritiesLocked(req.TestType, req.Status)
	if err := a.saveLocked(); err != nil {
		http.Error(w, "failed to save", http.StatusInternalServerError)
		return
	}

	resp := a.snapshotLocked()
	a.broadcastLocked()
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleItemRoute(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/items/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}

	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodPut:
			a.handleItemUpdate(w, r, id)
		case http.MethodDelete:
			a.handleItemDelete(w, r, id)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	if len(parts) == 2 && r.Method == http.MethodPost {
		a.handleItemAction(w, r, id, parts[1])
		return
	}

	http.NotFound(w, r)
}

func (a *App) handleItemUpdate(w http.ResponseWriter, r *http.Request, id int64) {
	var req struct {
		Name        string `json:"name"`
		SampleNo    string `json:"sample_no"`
		TestType    string `json:"test_type"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	name := strings.TrimSpace(req.Name)
	sampleNo := strings.TrimSpace(req.SampleNo)
	if name == "" || sampleNo == "" {
		http.Error(w, "name and sample number are required", http.StatusBadRequest)
		return
	}

	newType := normalizeCategory(req.TestType)

	a.mu.Lock()
	defer a.mu.Unlock()

	item := a.findItemLocked(id)
	if item == nil {
		http.NotFound(w, r)
		return
	}

	oldType := item.TestType
	oldStatus := item.Status

	item.Name = name
	item.SampleNo = sampleNo
	item.Description = strings.TrimSpace(req.Description)
	item.TestType = newType
	item.UpdatedAt = time.Now()

	if oldType != newType && (oldStatus == statusQueued || oldStatus == statusRunning) {
		item.Priority = a.nextPriorityLocked(newType, oldStatus)
		a.normalizePrioritiesLocked(oldType, oldStatus)
	}

	if err := a.saveLocked(); err != nil {
		http.Error(w, "failed to save", http.StatusInternalServerError)
		return
	}

	resp := a.snapshotLocked()
	a.broadcastLocked()
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleItemDelete(w http.ResponseWriter, r *http.Request, id int64) {
	a.mu.Lock()
	defer a.mu.Unlock()

	index := -1
	var removed TestItem
	for i := range a.items {
		if a.items[i].ID == id {
			index = i
			removed = a.items[i]
			break
		}
	}
	if index == -1 {
		http.NotFound(w, r)
		return
	}

	a.items = append(a.items[:index], a.items[index+1:]...)
	if removed.Status == statusQueued || removed.Status == statusRunning {
		a.normalizePrioritiesLocked(removed.TestType, removed.Status)
	}

	if err := a.saveLocked(); err != nil {
		http.Error(w, "failed to save", http.StatusInternalServerError)
		return
	}

	resp := a.snapshotLocked()
	a.broadcastLocked()
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleItemAction(w http.ResponseWriter, r *http.Request, id int64, action string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	item := a.findItemLocked(id)
	if item == nil {
		http.NotFound(w, r)
		return
	}

	now := time.Now()
	switch action {
	case "start":
		item.Status = statusRunning
		item.StartedAt = now
		item.Priority = a.nextPriorityLocked(item.TestType, statusRunning)
		a.normalizePrioritiesLocked(item.TestType, statusQueued)
	case "queue":
		item.Status = statusQueued
		item.Priority = a.nextPriorityLocked(item.TestType, statusQueued)
		a.normalizePrioritiesLocked(item.TestType, statusRunning)
	case "complete":
		if item.StartedAt.IsZero() {
			item.StartedAt = now
		}
		item.Status = statusCompleted
		item.Priority = 9999
		item.CompletedAt = now
		a.normalizePrioritiesLocked(item.TestType, statusRunning)
	default:
		http.NotFound(w, r)
		return
	}

	item.UpdatedAt = now

	if err := a.saveLocked(); err != nil {
		http.Error(w, "failed to save", http.StatusInternalServerError)
		return
	}

	if action == "complete" {
		if err := a.appendCompletionReportLocked(*item); err != nil {
			http.Error(w, "failed to export report", http.StatusInternalServerError)
			return
		}
	}

	resp := a.snapshotLocked()
	a.broadcastLocked()
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "stream not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := make(chan []byte, 4)

	a.mu.Lock()
	a.clients[ch] = struct{}{}
	initial, _ := json.Marshal(a.snapshotLocked())
	a.mu.Unlock()

	fmt.Fprintf(w, "data: %s\n\n", initial)
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			a.mu.Lock()
			delete(a.clients, ch)
			a.mu.Unlock()
			return
		case msg := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", msg)
			flusher.Flush()
		}
	}
}

func (a *App) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.currentUser(r); !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (a *App) currentUser(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	user, ok := a.sessions[cookie.Value]
	return user, ok
}

func (a *App) nextPriorityLocked(testType, status string) int {
	maxPriority := 0
	for _, item := range a.items {
		if item.TestType == testType && item.Status == status && item.Priority > maxPriority {
			maxPriority = item.Priority
		}
	}
	return maxPriority + 1
}

func (a *App) normalizePrioritiesLocked(testType, status string) {
	indexes := make([]int, 0)
	for i := range a.items {
		if a.items[i].TestType == testType && a.items[i].Status == status {
			indexes = append(indexes, i)
		}
	}

	sort.Slice(indexes, func(i, j int) bool {
		return a.items[indexes[i]].Priority < a.items[indexes[j]].Priority
	})

	for order, idx := range indexes {
		a.items[idx].Priority = order + 1
	}
}

func (a *App) findItemLocked(id int64) *TestItem {
	for i := range a.items {
		if a.items[i].ID == id {
			return &a.items[i]
		}
	}
	return nil
}

func isValidCategory(value string) bool {
	for _, category := range categoryOrder {
		if value == category {
			return true
		}
	}
	return false
}

func normalizeCategory(value string) string {
	switch strings.TrimSpace(value) {
	case "Cell Gap":
		return "Cell Gap"
	case "MCPD":
		return "MCPD"
	case "光学测试":
		return "光学测试"
	case "其他":
		return "其他"
	case "TFT单腔探针台":
		return "TFT单腔探针台"
	case "TFT多腔探针台":
		return "TFT多腔探针台"
	case "", "1", "2", "3", "血液", "尿液", "生化":
		return "其他"
	default:
		return "其他"
	}
}

func (a *App) appendCompletionReportLocked(item TestItem) error {
	reportTime := item.CompletedAt
	if reportTime.IsZero() {
		reportTime = time.Now()
	}

	reportPath := filepath.Join(a.reportDir, reportTime.Format("2006-01-02")+"_完成测试记录.csv")
	file, err := os.OpenFile(reportPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}

	if info.Size() == 0 {
		if _, err := file.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
			return err
		}
	}

	writer := csv.NewWriter(file)
	if info.Size() == 0 {
		header := []string{"序号", "项目名称", "样本编号", "检测类型", "备注", "开始时间", "完成时间", "操作员"}
		if err := writer.Write(header); err != nil {
			return err
		}
	}

	recordIndex, err := countCSVRecords(reportPath)
	if err != nil {
		return err
	}

	row := []string{
		strconv.Itoa(recordIndex),
		item.Name,
		item.SampleNo,
		item.TestType,
		item.Description,
		formatTime(item.StartedAt),
		formatTime(item.CompletedAt),
		item.Operator,
	}
	if err := writer.Write(row); err != nil {
		return err
	}
	writer.Flush()
	return writer.Error()
}

func countCSVRecords(path string) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	reader := csv.NewReader(file)
	records, err := reader.ReadAll()
	if err != nil {
		return 0, err
	}
	if len(records) <= 1 {
		return 1, nil
	}
	return len(records), nil
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02 15:04:05")
}

func (a *App) renderTemplate(w http.ResponseWriter, name string, data any) {
	if err := a.tmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func logRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start))
	})
}

func (a *App) shutdown(ctx context.Context) error {
	if a.httpServer == nil {
		return nil
	}
	return a.httpServer.Shutdown(ctx)
}
