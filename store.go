package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type Mapping struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // origin or path
	From      string `json:"from"`
	To        string `json:"to"`
	ForceText bool   `json:"forceText,omitempty"` // opt-in static JS literal rewriting
}

type Application struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Target             string    `json:"target"`
	AutoDiscover       bool      `json:"autoDiscover"`
	CompatMode         bool      `json:"compatMode"`
	HistoryMode        bool      `json:"historyMode"` // history-router SPA: keeps URLs app-relative at the gateway root
	InsecureTLS        bool      `json:"insecureTLS"`
	AllowCascadeTokens bool      `json:"allowCascadeTokens,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	Mappings           []Mapping `json:"mappings"`
}

type Event struct {
	At      time.Time `json:"at"`
	Type    string    `json:"type"`
	From    string    `json:"from,omitempty"`
	To      string    `json:"to,omitempty"`
	Status  int       `json:"status,omitempty"`
	Message string    `json:"message,omitempty"`
}

type DB struct {
	mu   sync.RWMutex
	apps map[string]Application
	logs map[string][]Event
	path string
}

func newDB(path string) (*DB, error) {
	db := &DB{apps: make(map[string]Application), logs: make(map[string][]Event), path: path}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(data) != 0 {
		var saved struct {
			Applications []Application `json:"applications"`
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			return nil, fmt.Errorf("读取配置失败: %w", err)
		}
		for _, app := range saved.Applications {
			db.apps[app.ID] = app
		}
	}
	return db, nil
}

func newID() string {
	bytes := make([]byte, 8)
	if _, err := rand.Read(bytes); err != nil {
		panic(err)
	}
	return hex.EncodeToString(bytes)
}

func (db *DB) saveLocked() error {
	apps := make([]Application, 0, len(db.apps))
	for _, app := range db.apps {
		apps = append(apps, app)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].CreatedAt.Before(apps[j].CreatedAt) })
	payload, err := json.MarshalIndent(struct {
		Applications []Application `json:"applications"`
	}{apps}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(db.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".gateway-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), db.path)
}

func (db *DB) list() []Application {
	db.mu.RLock()
	defer db.mu.RUnlock()
	out := make([]Application, 0, len(db.apps))
	for _, a := range db.apps {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}
func (db *DB) get(id string) (Application, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	a, ok := db.apps[id]
	return a, ok
}

var errAppNotFound = errors.New("应用不存在")

func (db *DB) update(id string, change func(*Application) error) (Application, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	app, ok := db.apps[id]
	if !ok {
		return Application{}, errAppNotFound
	}
	app.Mappings = slices.Clone(app.Mappings)
	if err := change(&app); err != nil {
		return Application{}, err
	}
	return app, db.putLocked(app)
}

func (db *DB) put(app Application) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.putLocked(app)
}

func (db *DB) putLocked(app Application) error {
	old, exists := db.apps[app.ID]
	db.apps[app.ID] = app
	if err := db.saveLocked(); err != nil {
		if exists {
			db.apps[app.ID] = old
		} else {
			delete(db.apps, app.ID)
		}
		return err
	}
	return nil
}
func (db *DB) delete(id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	old, ok := db.apps[id]
	if !ok {
		return errAppNotFound
	}
	delete(db.apps, id)
	if err := db.saveLocked(); err != nil {
		db.apps[id] = old
		return err
	}
	delete(db.logs, id)
	return nil
}
func (db *DB) record(id string, evt Event) {
	evt.At = time.Now()
	if len(evt.From) > 240 {
		evt.From = evt.From[:240]
	}
	if len(evt.To) > 240 {
		evt.To = evt.To[:240]
	}
	if len(evt.Message) > 300 {
		evt.Message = evt.Message[:300]
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := db.apps[id]; !ok {
		return
	}
	events := append(db.logs[id], evt)
	if len(events) > 200 {
		events = events[len(events)-200:]
	}
	db.logs[id] = events
}
func (db *DB) events(id string) []Event {
	db.mu.RLock()
	defer db.mu.RUnlock()
	e := db.logs[id]
	out := make([]Event, len(e))
	for i := range e {
		out[i] = e[len(e)-1-i]
	}
	return out
}

func checkOrigin(s string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(s))
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" || parsed.Path != "" {
		return "", errors.New("必须是 http:// 或 https:// 开头的完整 IP/域名和端口，不要带路径、查询参数或账号密码")
	}
	if parsed.Hostname() == "" {
		return "", errors.New("域名或 IP 不能为空")
	}
	return strings.TrimSuffix(parsed.String(), "/"), nil
}
func checkTarget(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("请输入 http:// 或 https:// 开头的完整目标地址（不允许包含用户名、密码或 #片段）")
	}
	if len(raw) > 2048 {
		return "", errors.New("地址过长")
	}
	return u.String(), nil
}
func cleanMapping(m Mapping) (Mapping, error) {
	m.Kind = strings.TrimSpace(m.Kind)
	m.From = strings.TrimSpace(m.From)
	m.To = strings.TrimSpace(m.To)
	if m.Kind == "origin" {
		from, err := checkOrigin(m.From)
		if err != nil {
			return m, fmt.Errorf("原始来源无效: %w", err)
		}
		to, err := checkTarget(m.To)
		if err != nil {
			return m, fmt.Errorf("目标无效: %w", err)
		}
		m.From = from
		m.To = to
	} else if m.Kind == "path" {
		if !strings.HasPrefix(m.From, "/") || strings.HasPrefix(m.From, "//") || strings.ContainsAny(m.From, "?#") || m.From == "/" || len(m.From) > 200 {
			return m, errors.New("路径规则必须以 / 开头，例如 /api，不能只有 /")
		}
		m.From = strings.TrimSuffix(m.From, "/")
		to, err := checkTarget(m.To)
		if err != nil {
			return m, fmt.Errorf("目标无效: %w", err)
		}
		m.To = to
	} else {
		return m, errors.New("映射类型只能是 origin 或 path")
	}
	if m.ID == "" {
		m.ID = newID()
	}
	return m, nil
}
