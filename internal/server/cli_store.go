package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var cliSlotName = regexp.MustCompile(`^[A-Za-z2-7]{26,128}$`)

const cliLogoutPending = "logout_pending"

var (
	errCLILogoutPending = &cliFailure{409, "cli_logout_pending", "此账号正在退出", "请重新提交此账号的 DELETE 请求完成清理"}
	errCLIStoreRecovery = &cliFailure{503, "cli_store_recovery_required", "已有账号目录，但缺少账号索引", "请从同一份备份恢复 accounts.json 后重试"}
	errCLIAccountStore  = &cliFailure{503, "cli_account_storage_unavailable", "此账号的凭据目录不可用", "请恢复账号目录、为此账号重新扫码或删除此账号"}
	errCLICleanup       = &cliFailure{503, "cli_cleanup_pending", "账号文件待清理", "请检查目录权限或文件占用，然后重试确认、查询账号状态或继续退出"}
)

type cliAccountInfo struct {
	AccountID string    `json:"account_id"`
	Status    string    `json:"status"`
	CheckedAt time.Time `json:"checked_at"`
}

type cliAccount struct {
	cliAccountInfo
	Slot         string   `json:"slot"`
	RetiredSlots []string `json:"retired_slots,omitempty"`
	LoggedOut    bool     `json:"logged_out,omitempty"`
	unavailable  bool
	gate         chan struct{}
}

func validCLIAccountID(id string) bool {
	return id != "" && len(id) <= 256 && id != "." && id != ".." && strings.TrimSpace(id) == id &&
		!strings.ContainsAny(id, `/\?#`) && strings.IndexFunc(id, unicode.IsControl) == -1
}

// The process owns this directory until shutdown. A second instance must never prune live credentials.
func (g *cliGateway) openStore() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lock != nil {
		return nil
	}
	root := g.root
	if root == "" {
		root = defaultCLIAccountsDir
	}
	if root == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return errCLIStore
		}
		root = filepath.Join(dir, "DouyinLive", "cli")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return errCLIStore
	}
	g.root = absolute
	for _, dir := range []string{g.root, filepath.Join(g.root, "slots"), filepath.Join(g.root, "pins")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return errCLIStore
		}
	}
	lock, err := os.OpenFile(filepath.Join(g.root, "gateway.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return errCLIStore
	}
	if err := lockCLIStore(lock); err != nil {
		lock.Close()
		return errCLIStore
	}
	if err := g.loadAccountsLocked(); err != nil {
		lock.Close()
		return err
	}
	g.lock = lock
	return nil
}

func (g *cliGateway) loadAccountsLocked() error {
	slots, err := os.ReadDir(filepath.Join(g.root, "slots"))
	if err != nil {
		return errCLIStore
	}
	pins, err := os.ReadDir(filepath.Join(g.root, "pins"))
	if err != nil {
		return errCLIStore
	}
	accounts := make(map[string]*cliAccount)
	content, err := os.ReadFile(filepath.Join(g.root, "accounts.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		if len(slots) != 0 {
			return errCLIStoreRecovery
		}
		// Commit an empty index before the first login creates a credential directory.
		g.accounts = accounts
		if err := g.saveLocked(); err != nil {
			return err
		}
	case err != nil:
		return errCLIStore
	default:
		if err := json.Unmarshal(content, &accounts); err != nil || accounts == nil {
			return errCLIStore
		}
	}
	inUse := make(map[string]bool, len(accounts))
	pruneSlots := true
	for id, account := range accounts {
		if account == nil || !validCLIAccountID(id) || account.AccountID != id || !cliSlotName.MatchString(account.Slot) || inUse[account.Slot] {
			return errCLIStore
		}
		inUse[account.Slot] = true
		for _, slot := range account.RetiredSlots {
			if !cliSlotName.MatchString(slot) || inUse[slot] {
				return errCLIStore
			}
			inUse[slot] = true
		}
		ready, _ := g.slotReady(account.Slot)
		account.unavailable = !ready
		if !ready && account.Status != cliLogoutPending {
			// A partial restore can contain intact credentials under a different slot name.
			pruneSlots = false
		}
		account.gate = make(chan struct{}, 1)
	}
	g.accounts = accounts
	for group, entries := range map[string][]os.DirEntry{"slots": slots, "pins": pins} {
		for _, entry := range entries {
			name := entry.Name()
			if cliSlotName.MatchString(name) && (group == "pins" || (pruneSlots && !inUse[name])) {
				// An abandoned login can still have an open file. Retry it on the next start.
				_ = g.removeDir(group, name)
			}
		}
	}
	for _, account := range accounts {
		// A busy old directory stays in the index and can be retried per account.
		if !account.unavailable && account.Status != cliLogoutPending {
			_ = g.finishRebindLocked(account)
		}
	}
	return nil
}

func (g *cliGateway) slotDir(slot string) string { return filepath.Join(g.root, "slots", slot) }

func (g *cliGateway) slotReady(slot string) (bool, error) {
	info, err := os.Lstat(g.slotDir(slot))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errCLIAccountStore
	}
	return info.IsDir(), nil
}

func (g *cliGateway) removeDir(group, token string) error {
	if (group != "slots" && group != "pins") || !cliSlotName.MatchString(token) {
		return errCLIStore
	}
	if group == "pins" {
		if err := os.Remove(g.pinPath(token)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.RemoveAll(filepath.Join(g.root, group, token))
}

func (g *cliGateway) finishRebindLocked(account *cliAccount) error {
	retired := account.RetiredSlots
	if len(retired) == 0 {
		return nil
	}
	// Keep the previous credentials recoverable if the new slot disappeared after binding.
	if ready, _ := g.slotReady(account.Slot); !ready {
		account.unavailable = true
		return errCLIAccountStore
	}
	var remaining []string
	for _, slot := range retired {
		if err := g.removeDir("slots", slot); err != nil {
			remaining = append(remaining, slot)
		}
	}
	if len(remaining) != len(retired) {
		account.RetiredSlots = remaining
		if err := g.saveLocked(); err != nil {
			account.RetiredSlots = retired
			return err
		}
	}
	if len(remaining) != 0 {
		return errCLICleanup
	}
	return nil
}

func (g *cliGateway) saveLocked() error {
	f, err := os.CreateTemp(g.root, ".accounts-*.tmp")
	if err != nil {
		return errCLIStore
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(g.accounts)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || os.Rename(f.Name(), filepath.Join(g.root, "accounts.json")) != nil {
		return errCLIStore
	}
	return nil
}

func (g *cliGateway) account(id string) (*cliAccount, error) {
	if !validCLIAccountID(id) {
		return nil, &cliFailure{400, "invalid_account_id", "请提供有效的 account_id", "请使用扫码确认返回的 open_id"}
	}
	if err := g.openStore(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if account := g.accounts[id]; account != nil {
		return account, nil
	}
	return nil, errCLIAccountMissing
}

func (g *cliGateway) checkBinding(account *cliAccount) error {
	ready, _ := g.slotReady(account.Slot)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.accounts[account.AccountID] != account {
		return errCLIAccountChanged
	}
	if account.Status == cliLogoutPending {
		return errCLILogoutPending
	}
	account.unavailable = !ready
	if !ready {
		return errCLIAccountStore
	}
	return g.finishRebindLocked(account)
}

func (a *App) handleCLIAccounts(w http.ResponseWriter, r *http.Request, id string) {
	query := r.URL.Query()
	offset, limit := 0, 50
	var err error
	if query.Has("offset") {
		offset, err = strconv.Atoi(query.Get("offset"))
	}
	if err == nil && query.Has("limit") {
		limit, err = strconv.Atoi(query.Get("limit"))
	}
	if err != nil || offset < 0 || limit < 1 || limit > 100 {
		a.writeAPIError(w, id, 400, "invalid_pagination", "账号分页参数无效", "offset 至少为 0，limit 为 1 到 100")
		return
	}
	g := a.cli
	if err := g.openStore(); err != nil {
		a.writeCLI(w, r, id, 0, nil, err)
		return
	}
	g.mu.Lock()
	list := make([]cliAccountInfo, 0, len(g.accounts))
	for _, account := range g.accounts {
		info := account.cliAccountInfo
		if info.Status != cliLogoutPending {
			if account.unavailable {
				info.Status = "storage_unavailable"
			} else if len(account.RetiredSlots) != 0 {
				info.Status = "cleanup_pending"
			}
		}
		list = append(list, info)
	}
	g.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].AccountID < list[j].AccountID })
	total := len(list)
	offset = min(offset, total)
	a.writeCLI(w, r, id, 200, map[string]any{"accounts": list[offset:min(offset+limit, total)], "total": total, "offset": offset, "limit": limit}, nil)
}

func (a *App) handleCLIAccountStatus(w http.ResponseWriter, r *http.Request, id string) {
	a.serveCLICommand(w, r, id, cliRequest{Command: "auth status", AccountID: r.PathValue("account_id")})
}

func (a *App) handleCLILogout(w http.ResponseWriter, r *http.Request, id string) {
	a.logoutCLIAccount(w, r, id, r.PathValue("account_id"))
}

func (a *App) logoutCLIAccount(w http.ResponseWriter, r *http.Request, id, accountID string) {
	if !a.allowCLIWrite(w, r, id) {
		return
	}
	g := a.cli
	account, err := g.account(accountID)
	if err == nil {
		err = g.execute(r.Context(), account.gate, func(ctx context.Context) error {
			return a.finishLogout(ctx, account)
		})
	}
	a.writeCLI(w, r, id, 200, map[string]string{"status": "logged_out"}, err)
}

func (a *App) finishLogout(ctx context.Context, account *cliAccount) error {
	g := a.cli
	g.mu.Lock()
	if g.accounts[account.AccountID] != account {
		g.mu.Unlock()
		return errCLIAccountChanged
	}
	retry := account.Status == cliLogoutPending
	if !retry {
		previous := account.Status
		account.Status = cliLogoutPending
		if err := g.saveLocked(); err != nil {
			account.Status = previous
			g.mu.Unlock()
			return err
		}
	}
	for _, l := range g.logins {
		if l.expected == account || l.bound == account {
			l.revoked = true
			if !l.busy {
				g.dropLoginLocked(l)
			}
		}
	}
	g.mu.Unlock()

	if !account.LoggedOut {
		ready, err := g.slotReady(account.Slot)
		if err != nil {
			return err
		}
		dir := g.slotDir(account.Slot)
		if ready && retry {
			// A crash can occur after the CLI logs out but before its result reaches disk.
			raw, err := a.invokeCLI(ctx, g.binary, []string{"auth", "status"}, nil, dir)
			if err != nil {
				return err
			}
			status, err := parseAuthStatus(raw)
			if err != nil {
				return err
			}
			if status.OpenID != "" && status.OpenID != account.AccountID {
				return errCLIAccountChanged
			}
			ready = status.LoggedIn || status.CredentialStatus != "missing"
		}
		if ready {
			if _, err := a.invokeCLI(ctx, g.binary, []string{"auth", "logout"}, nil, dir); err != nil {
				return err
			}
		}
		g.mu.Lock()
		account.LoggedOut = true
		err = g.saveLocked()
		if err != nil {
			account.LoggedOut = false
		}
		g.mu.Unlock()
		if err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, slot := range account.RetiredSlots {
		if g.removeDir("slots", slot) != nil {
			return errCLICleanup
		}
	}
	if err := g.removeDir("slots", account.Slot); err != nil {
		return errCLICleanup
	}
	delete(g.accounts, account.AccountID)
	if err := g.saveLocked(); err != nil {
		g.accounts[account.AccountID] = account
		return err
	}
	return nil
}

type cliPin struct {
	token, path string
	source      os.FileInfo
	refs        int
}

// Only an ownership marker lives in the account store, which may be mounted noexec.
func (g *cliGateway) pinPath(token string) string {
	return filepath.Join(filepath.Dir(g.binary), ".douyin-cli-"+token+"-"+filepath.Base(g.binary))
}

func (g *cliGateway) pinnedInPlace(path string) bool {
	g.pinMu.Lock()
	defer g.pinMu.Unlock()
	return g.pin != nil && g.pin.path == path
}

// A login may outlive a binary update. Share one immutable executable for each active generation.
func (g *cliGateway) pinBinary() (*cliPin, error) {
	g.pinMu.Lock()
	defer g.pinMu.Unlock()
	info, err := os.Lstat(g.binary)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errCLIUnavailable
	}
	if p := g.pin; p != nil && sameCLIBinary(p.source, info) {
		p.refs++
		return p, nil
	}
	token := rand.Text()
	dir := filepath.Join(g.root, "pins", token)
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, errCLIStore
	}
	path := g.pinPath(token)
	if err := os.Link(g.binary, path); err != nil {
		if err = copyPinnedCLI(g.binary, path); err != nil {
			_ = os.Remove(dir)
			// The updater defers replacement while a login needs the original executable.
			token, path = "", g.binary
		}
	}
	g.pin = &cliPin{token: token, path: path, source: info, refs: 1}
	return g.pin, nil
}

func copyPinnedCLI(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err := errors.Join(err, closeErr); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

func (g *cliGateway) releasePin(p *cliPin) {
	if p == nil {
		return
	}
	g.pinMu.Lock()
	defer g.pinMu.Unlock()
	p.refs--
	if p.refs == 0 {
		if g.pin == p {
			g.pin = nil
		}
		if p.token != "" {
			_ = g.removeDir("pins", p.token)
		}
	}
}
