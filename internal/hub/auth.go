package hub

// 后台鉴权：用户名 + 密码登录，登录后发一个随机会话令牌（cookie 里只放令牌，
// 不放任何口令派生物）。
//
// 口令存储用 PBKDF2-HMAC-SHA256（每账号一个 16 字节随机盐，600k 次迭代），
// 存储格式：pbkdf2$sha256$<迭代数>$<盐 hex>$<派生密钥 hex>
//
// 兼容旧库：早期版本存的是裸 sha256 十六进制（64 位、无 $ 分隔），
// 登录时仍接受，但校验通过后会立刻原地升级成 PBKDF2。

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Vincentkeio/kokoro/internal/store"
)

const (
	loginFailureWindow = 15 * time.Minute
	loginFailureLimit  = 5
)

type loginThrottle struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

func newLoginThrottle() *loginThrottle {
	return &loginThrottle{failures: make(map[string][]time.Time)}
}

func loginThrottleKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

func (l *loginThrottle) begin(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(now)
	if len(l.failures[key]) >= loginFailureLimit {
		return false
	}
	if len(l.failures) >= 4096 {
		return false
	}
	l.failures[key] = append(l.failures[key], now)
	return true
}

func (l *loginThrottle) succeeded(key string) {
	l.mu.Lock()
	delete(l.failures, key)
	l.mu.Unlock()
}

func (l *loginThrottle) prune(now time.Time) {
	for key, attempts := range l.failures {
		kept := attempts[:0]
		for _, at := range attempts {
			if now.Sub(at) < loginFailureWindow {
				kept = append(kept, at)
			}
		}
		if len(kept) == 0 {
			delete(l.failures, key)
		} else {
			l.failures[key] = kept
		}
	}
}

const (
	// adminCookie 后台会话 cookie 名。
	adminCookie = "kokoro_admin"
	// sessionTTL 会话有效期。
	sessionTTL = 7 * 24 * time.Hour
	// sessionKeyPrefix settings 表里会话记录的键前缀。
	sessionKeyPrefix = "adm_sess:"

	pbkdf2Iter    = 600_000
	pbkdf2KeyLen  = 32
	pbkdf2SaltLen = 16

	// settingAdminUser / settingAdminPass 管理员账号在 settings 里的键名。
	settingAdminUser = "admin_user"
	settingAdminPass = "admin_pass_hash"
)

// ---- 口令存储 ----

// hashPassword 生成 PBKDF2 口令串。
func hashPassword(pass string) (string, error) {
	salt := make([]byte, pbkdf2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pass, salt, pbkdf2Iter, pbkdf2KeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2$sha256$%d$%s$%s", pbkdf2Iter,
		hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

// verifyPassword 校验口令。
// 第二个返回值表示"这份旧哈希该升级了"（旧版裸 SHA-256 或低迭代数）。
func verifyPassword(stored, pass string) (ok bool, needsUpgrade bool) {
	if stored == "" {
		return false, false
	}
	if !strings.HasPrefix(stored, "pbkdf2$") {
		// 旧格式：裸 sha256 十六进制
		sum := sha256.Sum256([]byte(pass))
		given := hex.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(given), []byte(stored)) == 1 {
			return true, true
		}
		return false, false
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 5 || parts[1] != "sha256" {
		return false, false
	}
	iter, err := strconv.Atoi(parts[2])
	if err != nil || iter <= 0 || iter > 5_000_000 {
		return false, false
	}
	salt, err := hex.DecodeString(parts[3])
	if err != nil || len(salt) != pbkdf2SaltLen {
		return false, false
	}
	want, err := hex.DecodeString(parts[4])
	if err != nil || len(want) != pbkdf2KeyLen {
		return false, false
	}
	got, err := pbkdf2.Key(sha256.New, pass, salt, iter, len(want))
	if err != nil || subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false
	}
	return true, iter < pbkdf2Iter
}

// ---- 账号读写 ----

// adminUsername 返回当前管理员用户名；没有就返回 "admin"。
func (h *Hub) adminUsername() string {
	if v, err := h.store.GetSetting(settingAdminUser); err == nil && v != "" {
		return v
	}
	return "admin"
}

// setAdminCredentials 写入管理员用户名与口令哈希。
func (h *Hub) setAdminCredentials(user, pass string) error {
	return SetAdminCredentials(h.store, user, pass)
}

// hasControlChars 报告字符串里是否含控制字符。
//
// 终端粘贴（尤其括号粘贴）会把 ESC 转义序列一起送进 /dev/tty，安装器读到的
// 就是带转义序列的口令。这种口令能存进数据库，却永远没法在登录框里重新输出来，
// 等于把自己锁在门外，所以写入前一律拒绝。
func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidateAdminPassword 校验管理员口令：至少 8 位、不含控制字符。
// 后台表单、kokoro passwd 共用这一套规则，避免两处判断逐渐走偏。
func ValidateAdminPassword(pass string) error {
	if len(pass) < 8 {
		return errors.New("口令至少 8 位")
	}
	if hasControlChars(pass) {
		return errors.New("口令不能包含控制字符")
	}
	return nil
}

// SetAdminCredentials 供后台与命令行（kokoro passwd）共用：设置管理员账号。
// user 为空时保留原用户名（没有则用 "admin"）。这是唯一的口令重置入口，
// 因为口令明文不落盘，忘了只能重设。
func SetAdminCredentials(st *store.Store, user, pass string) error {
	return changeAdminCredentials(st, user, pass, "")
}

func changeAdminCredentials(st *store.Store, user, pass, expectedHash string) error {
	if st == nil {
		return errors.New("store 为空")
	}
	if err := ValidateAdminPassword(pass); err != nil {
		return err
	}
	if user == "" {
		if v, err := st.GetSetting(settingAdminUser); err == nil && v != "" {
			user = v
		} else {
			user = "admin"
		}
	}
	user = strings.TrimSpace(user)
	if user == "" || len([]rune(user)) > 32 {
		return errors.New("用户名不能为空且不超过 32 字")
	}
	hash, err := hashPassword(pass)
	if err != nil {
		return err
	}
	return replaceAdminCredentials(st, adminCredentials{User: user, PassHash: hash}, expectedHash)
}

// adminCredentials 是唯一管理员在 settings 里存的那两项（口令是哈希，不是明文）。
type adminCredentials struct {
	User     string
	PassHash string
}

// snapshotAdminCredentials 读当前管理员凭据；还没设置过账户时返回 nil。
func snapshotAdminCredentials(st *store.Store) *adminCredentials {
	if st == nil {
		return nil
	}
	hash, err := st.GetSetting(settingAdminPass)
	if err != nil || hash == "" {
		return nil
	}
	user, err := st.GetSetting(settingAdminUser)
	if err != nil || strings.TrimSpace(user) == "" {
		user = "admin"
	}
	return &adminCredentials{User: user, PassHash: hash}
}

// applyAdminCredentials 把凭据原样写进另一份数据库，并注销里面已有的会话。
//
// 这里只能写已有的哈希，不能走 SetAdminCredentials：那条路会重新加盐哈希，
// 而调用方手里只有摘要、没有明文。导入备份时用它把本机现在的账密带过去，
// 免得操作者被备份里那份旧密码挡在门外。
func applyAdminCredentials(st *store.Store, cred *adminCredentials) error {
	if st == nil || cred == nil {
		return nil
	}
	return replaceAdminCredentials(st, *cred, "")
}

// 浏览器改密时再次核对验证过的哈希，避免覆盖并发重置。命令行和恢复备份可直接重置。
func replaceAdminCredentials(st *store.Store, cred adminCredentials, expectedHash string) error {
	tx, err := st.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if expectedHash != "" {
		if err := checkAdminHash(tx, expectedHash); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO settings(key,value) VALUES (?,?),(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		settingAdminUser, cred.User, settingAdminPass, cred.PassHash); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM settings WHERE key GLOB ?", sessionKeyPrefix+"*"); err != nil {
		return err
	}
	return tx.Commit()
}

func checkAdminHash(tx *sql.Tx, expected string) error {
	var current string
	if err := tx.QueryRow("SELECT value FROM settings WHERE key=?", settingAdminPass).Scan(&current); err != nil {
		return err
	}
	if current == "" || current != expected {
		return errors.New("管理员凭据已更改，请重新登录")
	}
	return nil
}

// AdminCredentialsConfigured reports whether the single administrator has a
// password configured. The deploy bootstrapper uses this to avoid prompting or
// overwriting credentials on ordinary upgrades.
func AdminCredentialsConfigured(st *store.Store) bool {
	if st == nil {
		return false
	}
	hash, err := st.GetSetting(settingAdminPass)
	return err == nil && hash != ""
}

// AdminUsername returns the username for the site's single administrator.
func AdminUsername(st *store.Store) string {
	if st == nil {
		return ""
	}
	value, err := st.GetSetting(settingAdminUser)
	if err != nil || strings.TrimSpace(value) == "" {
		return "admin"
	}
	return value
}

// ensureAdmin 保证存在管理员账号。库里没有就生成一个随机口令，
// 并且**仅在日志里打印一次**（明文不落盘），其余时间无从找回，只能重设。
func (h *Hub) ensureAdmin() (user, pass string, created bool) {
	user = h.adminUsername()
	hash, err := h.store.GetSetting(settingAdminPass)
	if err != nil {
		log.Printf("[hub] 读取管理员账户失败: %v", err)
		return user, "", false
	}
	if hash != "" {
		return user, "", false
	}

	buf := make([]byte, 9)
	if _, err := rand.Read(buf); err != nil {
		log.Printf("[hub] 生成管理员口令失败: %v", err)
		return user, "", false
	}
	pass = hex.EncodeToString(buf)
	if user == "" {
		user = "admin"
	}
	if err := h.setAdminCredentials(user, pass); err != nil {
		log.Printf("[hub] 保存管理员账号失败: %v", err)
		return user, "", false
	}
	log.Printf("[hub] ==========================================")
	log.Printf("[hub] 已生成管理员账号: %s / %s", user, pass)
	log.Printf("[hub] 请立刻登录后台改成自己的密码（明文只在这里出现一次）")
	log.Printf("[hub] ==========================================")
	return user, pass, true
}

// ---- 会话 ----

// 验密在事务外完成。签发会话时确认凭据仍然有效，旧哈希升级也与会话一起提交。
func (h *Hub) newSession(w http.ResponseWriter, r *http.Request, user, hash, upgraded string) error {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	token := hex.EncodeToString(buf)
	now := time.Now()
	tx, err := h.store.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkAdminHash(tx, hash); err != nil {
		return err
	}
	var current string
	if err := tx.QueryRow("SELECT COALESCE(NULLIF((SELECT value FROM settings WHERE key=?),''),'admin')", settingAdminUser).Scan(&current); err != nil {
		return err
	}
	if current != user {
		return errors.New("管理员已更名，请重新登录")
	}
	if upgraded != "" {
		if _, err := tx.Exec("UPDATE settings SET value=? WHERE key=?", upgraded, settingAdminPass); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM settings WHERE key GLOB ? AND CAST(value AS INTEGER)<=?", sessionKeyPrefix+"*", now.UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO settings(key,value) VALUES(?,?)", sessionKeyPrefix+sessionID(token), now.Add(sessionTTL).UnixMilli()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || h.cfg.BehindProxy || h.cfg.TLSMode == "auto",
		MaxAge:   int(sessionTTL.Seconds()),
	})
	return nil
}

// dropSession 注销当前会话。
func (h *Hub) dropSession(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(adminCookie); err == nil && c.Value != "" {
		if _, err := h.store.DB().Exec("DELETE FROM settings WHERE key=?", sessionKeyPrefix+sessionID(c.Value)); err != nil {
			return err
		}
	}
	h.clearSessionCookie(w, r)
	return nil
}

func (h *Hub) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || h.cfg.BehindProxy || h.cfg.TLSMode == "auto",
		MaxAge:   -1,
	})
}

// adminAuthed 判断请求是否带着有效会话。
func (h *Hub) adminAuthed(r *http.Request) bool {
	c, err := r.Cookie(adminCookie)
	if err != nil || c.Value == "" || len(c.Value) > 128 {
		return false
	}
	v, err := h.store.GetSetting(sessionKeyPrefix + sessionID(c.Value))
	if err != nil || v == "" {
		return false
	}
	exp, err := strconv.ParseInt(v, 10, 64)
	if err != nil || exp <= time.Now().UnixMilli() {
		return false
	}
	return true
}

// sessionID 把会话令牌哈希成短一点的键，避免令牌本身写进数据库。
func sessionID(token string) string {
	sum := sha256.Sum256([]byte("kokoro-sess|" + token))
	return hex.EncodeToString(sum[:])[:32]
}
