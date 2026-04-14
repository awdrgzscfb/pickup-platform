package app

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

type Config struct {
	Addr          string
	DataDir       string
	DBPath        string
	AdminUsername string
	AdminPassword string
}

func loadConfig() Config {
	dataDir := envOr("DATA_DIR", "./data")
	return Config{
		Addr:          envOr("APP_ADDR", ":8080"),
		DataDir:       dataDir,
		DBPath:        envOr("DB_PATH", filepath.Join(dataDir, "pickup.db")),
		AdminUsername: envOr("ADMIN_USERNAME", "admin"),
		AdminPassword: envOr("ADMIN_PASSWORD", "admin123"),
	}
}

func envOr(k, d string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return d
	}
	return v
}

type App struct {
	cfg         Config
	db          *sql.DB
	tpls        *template.Template
	sessions    map[string]int64
	sessionsMux sync.RWMutex
}

type Tier struct {
	ID       int64
	Code     string
	Name     string
	Quantity int
	CreatedAt time.Time
}

type PickupCodeRow struct {
	Code      string
	TierName  string
	Status    string
	UsedAt    sql.NullTime
	CreatedAt time.Time
}

type PickupLogRow struct {
	CodeText   string
	TierName   string
	OutputType string
	Result     string
	ItemCount  int
	CreatedAt  time.Time
}

type AdminPageData struct {
	Message string
	Error   string

	Tiers []Tier

	InventoryTotal     int
	InventoryAvailable int
	InventoryUsed      int

	RecentCodes []PickupCodeRow
	RecentLogs  []PickupLogRow
}

type HomePageData struct {
	Message string
	Error   string
	Code    string
	Tier    *Tier
}

func Run() error {
	cfg := loadConfig()
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		return err
	}
	if err := initDB(db); err != nil {
		return err
	}
	if err := bootstrapAdmin(db, cfg.AdminUsername, cfg.AdminPassword); err != nil {
		return err
	}
	tpls, err := template.ParseGlob("templates/*.html")
	if err != nil {
		return err
	}

	app := &App{
		cfg:      cfg,
		db:       db,
		tpls:     tpls,
		sessions: map[string]int64{},
	}

	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.Dir("static"))))
	mux.HandleFunc("/", app.handleHome)
	mux.HandleFunc("/download", app.handleDownload)
	mux.HandleFunc("/admin/login", app.handleAdminLogin)
	mux.HandleFunc("/admin/logout", app.handleAdminLogout)
	mux.HandleFunc("/admin", app.handleAdminIndex)
	mux.HandleFunc("/admin/tiers/create", app.handleAdminTierCreate)
	mux.HandleFunc("/admin/codes/import", app.handleAdminCodeImport)
	mux.HandleFunc("/admin/inventory/import", app.handleAdminInventoryImport)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	fmt.Printf("pickup-platform listening on %s\n", cfg.Addr)
	return http.ListenAndServe(cfg.Addr, mux)
}

func initDB(db *sql.DB) error {
	sqls := []string{
		`PRAGMA journal_mode=WAL;`,
		`CREATE TABLE IF NOT EXISTS admins (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE TABLE IF NOT EXISTS tiers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			quantity INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE TABLE IF NOT EXISTS pickup_codes (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL UNIQUE,
			tier_id INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'unused',
			expire_at DATETIME,
			used_at DATETIME,
			output_type TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(tier_id) REFERENCES tiers(id)
		);`,
		`CREATE TABLE IF NOT EXISTS inventory_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			raw_json TEXT NOT NULL,
			email TEXT NOT NULL DEFAULT '',
			refresh_token TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'available',
			used_by_code_id INTEGER,
			used_at DATETIME,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(used_by_code_id) REFERENCES pickup_codes(id)
		);`,
		`CREATE TABLE IF NOT EXISTS pickup_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code_id INTEGER,
			code_text TEXT NOT NULL,
			tier_id INTEGER,
			output_type TEXT NOT NULL,
			item_count INTEGER NOT NULL DEFAULT 0,
			client_ip TEXT,
			user_agent TEXT,
			result TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_inventory_status_id ON inventory_items(status,id);`,
		`CREATE INDEX IF NOT EXISTS idx_pickup_codes_status ON pickup_codes(status);`,
	}
	for _, s := range sqls {
		if _, err := db.Exec(s); err != nil {
			return err
		}
	}
	if err := ensureColumn(db, "tiers", "quantity", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	if err := ensureColumn(db, "pickup_codes", "output_type", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureColumn(db, "pickup_logs", "item_count", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	return nil
}

func ensureColumn(db *sql.DB, tableName, columnName, columnDDL string) error {
	exists, err := hasColumn(db, tableName, columnName)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", tableName, columnName, columnDDL))
	return err
}

func hasColumn(db *sql.DB, tableName, columnName string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, columnName) {
			return true, nil
		}
	}
	return false, nil
}

func bootstrapAdmin(db *sql.DB, username, password string) error {
	var c int
	if err := db.QueryRow(`SELECT COUNT(1) FROM admins`).Scan(&c); err != nil {
		return err
	}
	if c > 0 {
		return nil
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO admins(username,password_hash) VALUES(?,?)`, strings.TrimSpace(username), string(h))
	return err
}

func (a *App) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = a.tpls.ExecuteTemplate(w, name, data)
}

func (a *App) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.render(w, "home.html", HomePageData{})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		a.render(w, "home.html", HomePageData{Error: "表单解析失败"})
		return
	}
	code := strings.TrimSpace(r.FormValue("code"))
	if code == "" {
		a.render(w, "home.html", HomePageData{Error: "请输入提取码"})
		return
	}
	tier, err := a.lookupCodeTier(code)
	if err != nil {
		a.render(w, "home.html", HomePageData{Error: err.Error(), Code: code})
		return
	}
	a.render(w, "home.html", HomePageData{
		Code:    code,
		Tier:    tier,
		Message: "提取码有效，请选择导出类型",
	})
}

func (a *App) lookupCodeTier(code string) (*Tier, error) {
	row := a.db.QueryRow(`
		SELECT t.id,t.code,t.name,t.quantity,t.created_at,c.status,c.expire_at
		FROM pickup_codes c JOIN tiers t ON c.tier_id=t.id
		WHERE c.code=?`, code)
	var t Tier
	var status string
	var expireAt sql.NullTime
	if err := row.Scan(&t.ID, &t.Code, &t.Name, &t.Quantity, &t.CreatedAt, &status, &expireAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("提取码不存在")
		}
		return nil, errors.New("查询失败")
	}
	if status != "unused" {
		return nil, errors.New("提取码已核销")
	}
	if expireAt.Valid && time.Now().After(expireAt.Time) {
		return nil, errors.New("提取码已过期")
	}
	return &t, nil
}

func (a *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	outputType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	packType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("pack")))
	if packType == "" {
		packType = "file"
	}
	if code == "" || (outputType != "cpa" && outputType != "sub2ai") {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
		return
	}
	if packType != "file" && packType != "zip" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad pack type"))
		return
	}

	payload, filename, contentType, err := a.consumeCodeAndBuildOutput(code, outputType, packType, clientIP(r), r.UserAgent())
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(err.Error()))
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", filename))
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	_, _ = w.Write(payload)
}

func (a *App) consumeCodeAndBuildOutput(code, outputType, packType, ip, ua string) ([]byte, string, string, error) {
	tx, err := a.db.Begin()
	if err != nil {
		return nil, "", "", errors.New("系统繁忙")
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(`
		SELECT c.id,c.status,c.expire_at,c.tier_id,t.name,t.quantity
		FROM pickup_codes c JOIN tiers t ON c.tier_id=t.id
		WHERE c.code=?`, code)

	var codeID int64
	var status string
	var expireAt sql.NullTime
	var tierID int64
	var tierName string
	var quantity int
	if err := row.Scan(&codeID, &status, &expireAt, &tierID, &tierName, &quantity); err != nil {
		a.insertLogTx(tx, 0, code, 0, outputType, 0, ip, ua, "not_found")
		return nil, "", "", errors.New("提取码不存在")
	}
	if status != "unused" {
		a.insertLogTx(tx, codeID, code, tierID, outputType, 0, ip, ua, "already_used")
		return nil, "", "", errors.New("提取码已核销")
	}
	if expireAt.Valid && time.Now().After(expireAt.Time) {
		a.insertLogTx(tx, codeID, code, tierID, outputType, 0, ip, ua, "expired")
		return nil, "", "", errors.New("提取码已过期")
	}
	if quantity <= 0 {
		a.insertLogTx(tx, codeID, code, tierID, outputType, 0, ip, ua, "invalid_tier_quantity")
		return nil, "", "", errors.New("档位数量配置异常")
	}

	items, err := a.fetchAvailableInventoryTx(tx, quantity)
	if err != nil {
		a.insertLogTx(tx, codeID, code, tierID, outputType, 0, ip, ua, "inventory_query_failed")
		return nil, "", "", errors.New("库存读取失败")
	}
	if len(items) < quantity {
		a.insertLogTx(tx, codeID, code, tierID, outputType, len(items), ip, ua, "insufficient_inventory")
		return nil, "", "", fmt.Errorf("库存不足，当前可用 %d 条，需要 %d 条", len(items), quantity)
	}

	itemIDs := make([]int64, 0, len(items))
	records := make([]map[string]any, 0, len(items))
	for _, it := range items {
		itemIDs = append(itemIDs, it.ID)
		records = append(records, it.Record)
	}

	payload, ext, contentType, err := buildOutput(records, outputType, packType)
	if err != nil {
		a.insertLogTx(tx, codeID, code, tierID, outputType, len(records), ip, ua, "render_failed")
		return nil, "", "", errors.New("导出失败")
	}

	if err := markInventoryUsedTx(tx, itemIDs, codeID); err != nil {
		return nil, "", "", errors.New("库存状态更新失败")
	}
	if _, err := tx.Exec(`UPDATE pickup_codes SET status='used', used_at=CURRENT_TIMESTAMP, output_type=? WHERE id=?`, outputType, codeID); err != nil {
		return nil, "", "", errors.New("提取码状态更新失败")
	}
	a.insertLogTx(tx, codeID, code, tierID, outputType, len(records), ip, ua, "ok")

	if err := tx.Commit(); err != nil {
		return nil, "", "", errors.New("提交失败")
	}

	filename := fmt.Sprintf("%s-%s-%s.%s", sanitizeFileName(tierName), outputType, time.Now().Format("20060102150405"), ext)
	return payload, filename, contentType, nil
}

type inventoryItem struct {
	ID     int64
	Record map[string]any
}

func (a *App) fetchAvailableInventoryTx(tx *sql.Tx, quantity int) ([]inventoryItem, error) {
	rows, err := tx.Query(`SELECT id,raw_json FROM inventory_items WHERE status='available' ORDER BY id ASC LIMIT ?`, quantity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]inventoryItem, 0, quantity)
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return nil, err
		}
		out = append(out, inventoryItem{ID: id, Record: rec})
	}
	return out, nil
}

func markInventoryUsedTx(tx *sql.Tx, ids []int64, codeID int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, 0, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, codeID)
	for _, id := range ids {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	query := fmt.Sprintf(
		`UPDATE inventory_items SET status='used', used_by_code_id=?, used_at=CURRENT_TIMESTAMP WHERE id IN (%s)`,
		strings.Join(placeholders, ","),
	)
	_, err := tx.Exec(query, args...)
	return err
}

func (a *App) insertLogTx(tx *sql.Tx, codeID int64, code string, tierID int64, outputType string, itemCount int, ip, ua, result string) {
	_, _ = tx.Exec(
		`INSERT INTO pickup_logs(code_id,code_text,tier_id,output_type,item_count,client_ip,user_agent,result) VALUES(?,?,?,?,?,?,?,?)`,
		codeID, code, tierID, outputType, itemCount, ip, ua, result,
	)
}

func buildOutput(records []map[string]any, outputType, packType string) ([]byte, string, string, error) {
	if packType == "zip" {
		zipBytes, err := buildOutputZip(records, outputType)
		if err != nil {
			return nil, "", "", err
		}
		return zipBytes, "zip", "application/zip", nil
	}
	if outputType == "cpa" {
		payload, err := json.MarshalIndent(records, "", "  ")
		if err != nil {
			return nil, "", "", err
		}
		return append(payload, '\n'), "json", "application/json; charset=utf-8", nil
	}
	payload, err := renderSub2AIBundle(records)
	if err != nil {
		return nil, "", "", err
	}
	return []byte(payload), "json", "application/json; charset=utf-8", nil
}

func buildOutputZip(records []map[string]any, outputType string) ([]byte, error) {
	buf := bytes.NewBuffer(nil)
	zw := zip.NewWriter(buf)

	if outputType == "cpa" {
		payload, err := json.MarshalIndent(records, "", "  ")
		if err != nil {
			return nil, err
		}
		w, err := zw.Create("cpa_accounts.json")
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(append(payload, '\n')); err != nil {
			return nil, err
		}
	} else {
		bundleText, err := renderSub2AIBundle(records)
		if err != nil {
			return nil, err
		}
		bw, err := zw.Create("all_accounts.json")
		if err != nil {
			return nil, err
		}
		if _, err := bw.Write([]byte(bundleText)); err != nil {
			return nil, err
		}

		refreshText := renderRefreshTokens(records)
		rw, err := zw.Create("refresh_tokens.txt")
		if err != nil {
			return nil, err
		}
		if _, err := rw.Write([]byte(refreshText)); err != nil {
			return nil, err
		}
	}

	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func renderSub2AIBundle(records []map[string]any) (string, error) {
	payload := map[string]any{
		"exported_at": time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		"proxies":     []any{},
		"accounts":    normalizeBundleAccounts(records),
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

func renderRefreshTokens(records []map[string]any) string {
	lines := make([]string, 0, len(records))
	for _, record := range records {
		token := extractRefreshToken(record)
		if token != "" {
			lines = append(lines, token)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func normalizeBundleAccounts(records []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(records))
	for i, record := range records {
		if isSub2APIAccount(record) {
			out = append(out, record)
			continue
		}
		if _, ok := record["access_token"]; ok {
			if _, ok2 := record["account_id"]; ok2 {
				out = append(out, convertCPARecordToSub2API(record, i+1))
				continue
			}
		}
		out = append(out, record)
	}
	return out
}

func isSub2APIAccount(record map[string]any) bool {
	credentials, ok := record["credentials"].(map[string]any)
	if !ok {
		return false
	}
	_, hasName := record["name"].(string)
	platform, _ := record["platform"].(string)
	typ, _ := record["type"].(string)
	return hasName && credentials != nil && platform == "openai" && typ == "oauth"
}

func convertCPARecordToSub2API(record map[string]any, index int) map[string]any {
	authInfo := mapFromAny(decodeJWTPayload(stringValue(record["access_token"]))["https://api.openai.com/auth"])
	idAuth := mapFromAny(decodeJWTPayload(stringValue(record["id_token"]))["https://api.openai.com/auth"])

	expiresAt := parseExpiredTime(record["expired"])
	if expiresAt == 0 {
		if exp, ok := decodeJWTPayload(stringValue(record["access_token"]))["exp"].(float64); ok {
			expiresAt = int64(exp)
		}
	}

	organizationID := ""
	if orgs, ok := idAuth["organizations"].([]any); ok && len(orgs) > 0 {
		if first, ok := orgs[0].(map[string]any); ok {
			organizationID = stringValue(first["id"])
		}
	}

	email := extractEmail(record)
	name := email
	if name == "" {
		name = fmt.Sprintf("account-%04d", index)
	}

	return map[string]any{
		"name":     name,
		"platform": "openai",
		"type":     "oauth",
		"credentials": map[string]any{
			"access_token":       stringValue(record["access_token"]),
			"chatgpt_account_id": stringValue(record["account_id"]),
			"chatgpt_user_id":    stringValue(authInfo["chatgpt_user_id"]),
			"expires_at":         expiresAt,
			"expires_in":         864000,
			"organization_id":    organizationID,
			"refresh_token":      extractRefreshToken(record),
		},
		"extra": map[string]any{
			"email": email,
		},
		"concurrency":           10,
		"priority":              1,
		"rate_multiplier":       1,
		"auto_pause_on_expired": true,
	}
}

func decodeJWTPayload(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || strings.TrimSpace(parts[1]) == "" {
		return map[string]any{}
	}
	payload := parts[1]
	padding := len(payload) % 4
	if padding > 0 {
		payload += strings.Repeat("=", 4-padding)
	}
	raw, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func parseExpiredTime(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		text := strings.TrimSpace(x)
		if text == "" {
			return 0
		}
		if allDigits(text) {
			n, _ := strconv.ParseInt(text, 10, 64)
			return n
		}
		if strings.HasSuffix(text, "Z") {
			text = strings.TrimSuffix(text, "Z") + "+00:00"
		}
		t, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return 0
		}
		return t.Unix()
	default:
		return 0
	}
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func mapFromAny(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func stringValue(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", x))
	}
}

func extractEmail(record map[string]any) string {
	if email := stringValue(record["email"]); email != "" && email != "<nil>" {
		return email
	}
	extra := mapFromAny(record["extra"])
	email := stringValue(extra["email"])
	if email == "<nil>" {
		return ""
	}
	return email
}

func extractRefreshToken(record map[string]any) string {
	if token := stringValue(record["refresh_token"]); token != "" && token != "<nil>" {
		return token
	}
	credentials := mapFromAny(record["credentials"])
	token := stringValue(credentials["refresh_token"])
	if token == "<nil>" {
		return ""
	}
	return token
}

func (a *App) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.render(w, "admin_login.html", AdminPageData{})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	_ = r.ParseForm()
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	var id int64
	var hash string
	if err := a.db.QueryRow(`SELECT id,password_hash FROM admins WHERE username=?`, username).Scan(&id, &hash); err != nil {
		a.render(w, "admin_login.html", AdminPageData{Error: "用户名或密码错误"})
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		a.render(w, "admin_login.html", AdminPageData{Error: "用户名或密码错误"})
		return
	}

	sid := randomToken(24)
	a.sessionsMux.Lock()
	a.sessions[sid] = id
	a.sessionsMux.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     "pp_session",
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400,
	})
	http.Redirect(w, r, "/admin", http.StatusFound)
}

func (a *App) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("pp_session")
	if err == nil {
		a.sessionsMux.Lock()
		delete(a.sessions, c.Value)
		a.sessionsMux.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "pp_session", Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

func (a *App) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	c, err := r.Cookie("pp_session")
	if err != nil || c.Value == "" {
		http.Redirect(w, r, "/admin/login", http.StatusFound)
		return false
	}
	a.sessionsMux.RLock()
	_, ok := a.sessions[c.Value]
	a.sessionsMux.RUnlock()
	if !ok {
		http.Redirect(w, r, "/admin/login", http.StatusFound)
		return false
	}
	return true
}

func (a *App) handleAdminIndex(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	a.adminBack(w, "", "")
}

func (a *App) listTiers() ([]Tier, error) {
	rows, err := a.db.Query(`SELECT id,code,name,quantity,created_at FROM tiers ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Tier, 0)
	for rows.Next() {
		var t Tier
		if err := rows.Scan(&t.ID, &t.Code, &t.Name, &t.Quantity, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func (a *App) handleAdminTierCreate(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		a.adminBack(w, "", "表单解析失败")
		return
	}

	code := strings.ToLower(strings.TrimSpace(r.FormValue("code")))
	name := strings.TrimSpace(r.FormValue("name"))
	qty, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("quantity")))
	if code == "" || name == "" || qty <= 0 {
		a.adminBack(w, "", "档位代码、名称、数量都必填且数量需大于0")
		return
	}

	_, err := a.db.Exec(`INSERT INTO tiers(code,name,quantity,updated_at) VALUES(?,?,?,CURRENT_TIMESTAMP)
	ON CONFLICT(code) DO UPDATE SET name=excluded.name,quantity=excluded.quantity,updated_at=CURRENT_TIMESTAMP`, code, name, qty)
	if err != nil {
		a.adminBack(w, "", "保存档位失败")
		return
	}
	a.adminBack(w, "档位保存成功", "")
}

func (a *App) handleAdminCodeImport(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		a.adminBack(w, "", "表单解析失败")
		return
	}

	tierID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("tier_id")), 10, 64)
	if tierID <= 0 {
		a.adminBack(w, "", "请选择档位")
		return
	}
	expireRaw := strings.TrimSpace(r.FormValue("expire_at"))
	var expireAt *time.Time
	if expireRaw != "" {
		t, err := time.Parse("2006-01-02", expireRaw)
		if err != nil {
			a.adminBack(w, "", "过期时间格式应为 YYYY-MM-DD")
			return
		}
		expireAt = &t
	}

	codes := make([]string, 0, 128)
	textarea := strings.TrimSpace(r.FormValue("codes"))
	if textarea != "" {
		codes = append(codes, splitCodes(textarea)...)
	}
	file, _, err := r.FormFile("codes_file")
	if err == nil {
		defer file.Close()
		b, _ := io.ReadAll(file)
		codes = append(codes, splitCodes(string(b))...)
	}
	if len(codes) == 0 {
		a.adminBack(w, "", "请提供提取码")
		return
	}

	inserted, skipped := 0, 0
	for _, c := range codes {
		if c == "" {
			continue
		}
		if expireAt != nil {
			_, err = a.db.Exec(`INSERT INTO pickup_codes(code,tier_id,expire_at) VALUES(?,?,?)`, c, tierID, expireAt.Format(time.RFC3339))
		} else {
			_, err = a.db.Exec(`INSERT INTO pickup_codes(code,tier_id) VALUES(?,?)`, c, tierID)
		}
		if err != nil {
			skipped++
			continue
		}
		inserted++
	}
	a.adminBack(w, fmt.Sprintf("提取码导入完成，成功 %d，跳过 %d", inserted, skipped), "")
}

func (a *App) handleAdminInventoryImport(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseMultipartForm(128 << 20); err != nil {
		a.adminBack(w, "", "表单解析失败")
		return
	}

	rawText := strings.TrimSpace(r.FormValue("inventory_text"))
	file, _, err := r.FormFile("inventory_file")
	if err == nil {
		defer file.Close()
		b, _ := io.ReadAll(file)
		if strings.TrimSpace(rawText) != "" {
			rawText += "\n"
		}
		rawText += string(b)
	}
	if strings.TrimSpace(rawText) == "" {
		a.adminBack(w, "", "请提供固定格式原始内容")
		return
	}

	records, err := parseRawRecords(rawText)
	if err != nil {
		a.adminBack(w, "", "库存导入失败：格式无法解析")
		return
	}
	if len(records) == 0 {
		a.adminBack(w, "", "未解析到有效记录")
		return
	}

	inserted := 0
	for _, record := range records {
		b, err := json.Marshal(record)
		if err != nil {
			continue
		}
		email := extractEmail(record)
		refresh := extractRefreshToken(record)
		_, err = a.db.Exec(`INSERT INTO inventory_items(raw_json,email,refresh_token) VALUES(?,?,?)`, string(b), email, refresh)
		if err != nil {
			continue
		}
		inserted++
	}
	a.adminBack(w, fmt.Sprintf("库存导入完成，新增 %d 条", inserted), "")
}

func parseRawRecords(raw string) ([]map[string]any, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, nil
	}

	if strings.HasPrefix(text, "[") {
		var arr []map[string]any
		if err := json.Unmarshal([]byte(text), &arr); err != nil {
			return nil, err
		}
		return arr, nil
	}
	if strings.HasPrefix(text, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(text), &obj); err == nil {
			if accounts, ok := obj["accounts"].([]any); ok {
				out := make([]map[string]any, 0, len(accounts))
				for _, item := range accounts {
					if m, ok := item.(map[string]any); ok {
						out = append(out, m)
					}
				}
				return out, nil
			}
			return []map[string]any{obj}, nil
		}
	}

	lines := strings.Split(strings.ReplaceAll(raw, "\r", ""), "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		row := strings.TrimSpace(line)
		if row == "" {
			continue
		}
		if strings.HasSuffix(row, ",") {
			row = strings.TrimSpace(strings.TrimSuffix(row, ","))
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(row), &obj); err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, nil
}

func splitCodes(raw string) []string {
	raw = strings.ReplaceAll(raw, "\r", "")
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, ",") {
			r := csv.NewReader(strings.NewReader(line))
			rec, err := r.Read()
			if err == nil && len(rec) > 0 {
				line = strings.TrimSpace(rec[0])
			}
		}
		if line != "" {
			out = append(out, line)
		}
	}
	return dedupe(out)
}

func dedupe(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func (a *App) adminBack(w http.ResponseWriter, msg, errMsg string) {
	tiers, _ := a.listTiers()
	total, available, used := a.getInventoryStats()
	codes, _ := a.listRecentCodes(20)
	logs, _ := a.listRecentLogs(20)
	a.render(w, "admin_index.html", AdminPageData{
		Message:            msg,
		Error:              errMsg,
		Tiers:              tiers,
		InventoryTotal:     total,
		InventoryAvailable: available,
		InventoryUsed:      used,
		RecentCodes:        codes,
		RecentLogs:         logs,
	})
}

func (a *App) getInventoryStats() (total, available, used int) {
	_ = a.db.QueryRow(`SELECT COUNT(1) FROM inventory_items`).Scan(&total)
	_ = a.db.QueryRow(`SELECT COUNT(1) FROM inventory_items WHERE status='available'`).Scan(&available)
	_ = a.db.QueryRow(`SELECT COUNT(1) FROM inventory_items WHERE status='used'`).Scan(&used)
	return
}

func (a *App) listRecentCodes(limit int) ([]PickupCodeRow, error) {
	rows, err := a.db.Query(`
		SELECT c.code, COALESCE(t.name,''), c.status, c.used_at, c.created_at
		FROM pickup_codes c
		LEFT JOIN tiers t ON c.tier_id=t.id
		ORDER BY c.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]PickupCodeRow, 0, limit)
	for rows.Next() {
		var it PickupCodeRow
		if err := rows.Scan(&it.Code, &it.TierName, &it.Status, &it.UsedAt, &it.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, nil
}

func (a *App) listRecentLogs(limit int) ([]PickupLogRow, error) {
	rows, err := a.db.Query(`
		SELECT l.code_text, COALESCE(t.name,''), l.output_type, l.result, l.item_count, l.created_at
		FROM pickup_logs l
		LEFT JOIN tiers t ON l.tier_id=t.id
		ORDER BY l.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]PickupLogRow, 0, limit)
	for rows.Next() {
		var it PickupLogRow
		if err := rows.Scan(&it.CodeText, &it.TierName, &it.OutputType, &it.Result, &it.ItemCount, &it.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, nil
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func sanitizeFileName(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.ReplaceAll(s, " ", "_")
	clean := make([]rune, 0, len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			clean = append(clean, r)
		}
	}
	if len(clean) == 0 {
		return "tier"
	}
	return string(clean)
}

func clientIP(r *http.Request) string {
	xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[0])
	}
	return r.RemoteAddr
}
