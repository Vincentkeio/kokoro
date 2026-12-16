package hub

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Vincentkeio/kokoro/internal/model"
)

func TestLoginUpgradesOldPBKDF2OnlyOnSuccess(t *testing.T) {
	h, st := newTestHub(t)
	salt := make([]byte, pbkdf2SaltLen)
	const pass = "previous-password"
	old, err := pbkdf2.Key(sha256.New, pass, salt, 100000, pbkdf2KeyLen)
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("pbkdf2$sha256$100000$%x$%x", salt, old)
	if err := st.SetSettings(map[string]string{settingAdminUser: "boss", settingAdminPass: hash, sessionKeyPrefix + "expired": "1", "admXsess:keep": "untouched"}); err != nil {
		t.Fatal(err)
	}
	login := func(path, password string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(url.Values{"username": {"boss"}, "password": {password}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.handleAdmin(w, req)
		return w
	}
	if w := login("/admin?password="+pass, ""); len(w.Result().Cookies()) != 0 || mustSetting(t, st, settingAdminPass) != hash {
		t.Fatal("failed login changed credentials")
	}
	if w := login("/admin", pass); w.Code != 303 || len(w.Result().Cookies()) != 1 {
		t.Fatal("legacy login failed")
	}
	if ok, upgrade := verifyPassword(mustSetting(t, st, settingAdminPass), pass); !ok || upgrade {
		t.Fatal("hash was not upgraded")
	}
	sessions, err := st.ListSettings(sessionKeyPrefix)
	if err != nil || len(sessions) != 1 || sessions[sessionKeyPrefix+"expired"] != "" || mustSetting(t, st, "admXsess:keep") != "untouched" {
		t.Fatal("unexpected session cleanup")
	}
}

func TestCredentialResetRollbackAndStaleLogin(t *testing.T) {
	h, st := newTestHub(t)
	if err := st.SetSettings(map[string]string{settingAdminUser: "before", settingAdminPass: "old-hash", sessionKeyPrefix + "old": "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`CREATE TRIGGER block_session_removal BEFORE DELETE ON settings WHEN OLD.key='adm_sess:old' BEGIN SELECT RAISE(ABORT,'test rollback'); END`); err != nil {
		t.Fatal(err)
	}
	next := adminCredentials{User: "after", PassHash: "new-hash"}
	if err := applyAdminCredentials(st, &next); err == nil {
		t.Fatal("expected transaction failure")
	}
	if mustSetting(t, st, settingAdminUser) != "before" || mustSetting(t, st, settingAdminPass) != "old-hash" || mustSetting(t, st, sessionKeyPrefix+"old") != "1" {
		t.Fatal("partial credential change")
	}
	if _, err := st.DB().Exec("DROP TRIGGER block_session_removal"); err != nil {
		t.Fatal(err)
	}
	if err := applyAdminCredentials(st, &next); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := h.newSession(w, httptest.NewRequest("POST", "/admin", nil), "before", "old-hash", "upgraded"); err == nil || w.Header().Get("Set-Cookie") != "" {
		t.Fatal("stale login opened session")
	}
	if mustSetting(t, st, settingAdminPass) != "new-hash" {
		t.Fatal("stale login overwrote reset")
	}
	if sessions, err := st.ListSettings(sessionKeyPrefix); err != nil || len(sessions) != 0 {
		t.Fatal("sessions not removed")
	}
}

func TestAdminTaskStreamEndsAfterLogout(t *testing.T) {
	h, _ := newTestHub(t)
	cookies := loginAsAdmin(t, h)
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/admin/stream/tasks?all=1", nil)
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Do(withCookies(req, cookies))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status %v", res.Status)
	}
	if err := h.dropSession(httptest.NewRecorder(), req); err != nil {
		t.Fatal(err)
	}
	h.broker.broadcastAdmin("*", "task_list", map[string]string{"html": "after-logout"})
	data, err := io.ReadAll(res.Body)
	if err != nil || !strings.Contains(string(data), "event: task_list") || strings.Contains(string(data), "after-logout") {
		t.Fatalf("unexpected stream after logout: %v", err)
	}
}

func TestOverviewTrafficMatchesPublicSearchResults(t *testing.T) {
	h, st := newTestHub(t)
	for i, name := range []string{"match-one", "other", "match-secret", "match-link"} {
		n := mkNode(t, st, name, "JP", "JP", "")
		if i >= 2 {
			vis := model.VisibilityPrivate
			if i == 3 {
				vis = model.VisibilityUnlisted
			}
			if err := st.SetNodeVisibility(n.ID, vis); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.DB().Exec("INSERT INTO metrics_5m(node_id,bucket,net_up_avg,net_down_avg,samples) VALUES(?,?,?,?,1)", n.ID, time.Now().UnixMilli(), 1<<i, 0); err != nil {
			t.Fatal(err)
		}
	}
	for path, total := range map[string]int64{"/": 900, "/search?q=match": 300, "/search?q=nohits": 0} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		body := w.Body.String()
		for _, label := range []string{"今日流量", "本月流量"} {
			_, rest, ok := strings.Cut(body, label+"</span>")
			if !ok || !strings.HasPrefix(strings.TrimSpace(rest), `<b class="rv sm">`+FmtBytes(total)+"</b>") {
				t.Errorf("%s %s does not match visible nodes", path, label)
			}
		}
	}
}
