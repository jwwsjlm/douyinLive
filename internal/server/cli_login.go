package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const cliLoginLifetime = 5 * time.Minute

type cliLogin struct {
	id, slot                            string
	expected, bound                     *cliAccount
	expires, next                       time.Time
	interval                            int
	qr                                  []byte
	pin                                 *cliPin
	timer                               *time.Timer
	busy, authorized, revoked, ownsSlot bool
	force                               bool
}

type cliLoginView struct {
	LoginID    string    `json:"login_id"`
	Status     string    `json:"status"`
	AccountID  string    `json:"account_id,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
	RetryAfter int       `json:"retry_after_seconds,omitempty"`
	QRURL      string    `json:"qr_url,omitempty"`
	QRDataURL  string    `json:"qr_data_url,omitempty"`
}

func (g *cliGateway) dropLoginLocked(l *cliLogin) {
	delete(g.logins, l.id)
	if l.timer != nil {
		l.timer.Stop()
	}
	g.releasePin(l.pin)
	l.pin, l.qr = nil, nil
	if l.bound == nil && l.ownsSlot {
		_ = g.removeDir("slots", l.slot)
	}
}

func (g *cliGateway) liveLoginLocked(l *cliLogin) bool {
	if l == nil || l.revoked || !time.Now().Before(l.expires) {
		return false
	}
	if l.bound != nil {
		return g.accounts[l.bound.AccountID] == l.bound
	}
	return l.expected == nil || g.accounts[l.expected.AccountID] == l.expected
}

func (g *cliGateway) armLoginTimerLocked(l *cliLogin) {
	if l.timer != nil {
		l.timer.Stop()
	}
	l.timer = time.AfterFunc(time.Until(l.expires), func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.logins[l.id] == l && !l.busy && !time.Now().Before(l.expires) {
			g.dropLoginLocked(l)
		}
	})
}

func (l *cliLogin) view(withQR bool) (int, cliLoginView) {
	v := cliLoginView{LoginID: l.id, ExpiresAt: l.expires, Status: "pending"}
	if l.bound != nil {
		v.Status, v.AccountID = "success", l.bound.AccountID
		return 200, v
	}
	v.RetryAfter = max(1, int((time.Until(l.next)+time.Second-1)/time.Second))
	if len(l.qr) != 0 {
		v.QRURL = "/api/v1/cli/logins/" + l.id + "/qr.png"
		if withQR {
			v.QRDataURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(l.qr)
		}
	}
	return 202, v
}

func (a *App) handleCLILogin(w http.ResponseWriter, r *http.Request, id string) {
	var request struct {
		AccountID string `json:"account_id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		body := &request
		if !a.readAPIRequest(w, r, id, &body, "请提交 {}，重新授权时可提供 account_id") {
			return
		}
		if body == nil {
			a.writeAPIError(w, id, 400, "invalid_json", "扫码请求必须是对象", "请提交 {}")
			return
		}
	}
	a.beginCLILogin(w, r, id, request.AccountID, false)
}

func (a *App) beginCLILogin(w http.ResponseWriter, r *http.Request, id, accountID string, force bool) {
	if !a.allowCLIWrite(w, r, id) {
		return
	}
	g := a.cli
	if err := g.openStore(); err != nil {
		a.writeCLI(w, r, id, 0, nil, err)
		return
	}
	l := &cliLogin{id: rand.Text(), slot: rand.Text(), busy: true, force: force, expires: time.Now().Add(cliLoginLifetime)}
	if accountID != "" {
		var err error
		l.expected, err = g.account(accountID)
		if err != nil {
			a.writeCLI(w, r, id, 0, nil, err)
			return
		}
	}
	g.mu.Lock()
	if l.expected != nil && l.expected.Status == cliLogoutPending {
		g.mu.Unlock()
		a.writeCLI(w, r, id, 0, nil, errCLILogoutPending)
		return
	}
	// Bound unclaimed QR images and private directories when callers abandon scans.
	pending := 0
	for _, active := range g.logins {
		if active.bound == nil {
			pending++
		}
	}
	if pending >= 256 {
		g.mu.Unlock()
		g.metrics.cliBusy.Add(1)
		a.writeCLI(w, r, id, 0, nil, errCLIBusy)
		return
	}
	g.logins[l.id] = l
	g.mu.Unlock()
	a.advanceLogin(w, r, id, l, true)
}

func (a *App) handleCLIComplete(w http.ResponseWriter, r *http.Request, id string) {
	a.completeCLILogin(w, r, id, r.PathValue("login_id"))
}

func (a *App) completeCLILogin(w http.ResponseWriter, r *http.Request, id, loginID string) {
	if !a.allowCLIWrite(w, r, id) {
		return
	}
	g := a.cli
	g.mu.Lock()
	l := g.logins[loginID]
	if !g.liveLoginLocked(l) {
		g.mu.Unlock()
		a.writeCLI(w, r, id, 0, nil, errCLILoginGone)
		return
	}
	if l.bound != nil || l.busy || time.Now().Before(l.next) {
		if l.bound != nil {
			if err := g.finishRebindLocked(l.bound); err != nil {
				g.mu.Unlock()
				a.writeCLI(w, r, id, 0, nil, err)
				return
			}
		}
		status, view := l.view(false)
		g.mu.Unlock()
		if view.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(view.RetryAfter))
		}
		a.writeCLI(w, r, id, status, view, nil)
		return
	}
	l.busy = true
	g.mu.Unlock()
	a.advanceLogin(w, r, id, l, false)
}

func (a *App) handleCLILoginQR(w http.ResponseWriter, r *http.Request, id string) {
	g := a.cli
	g.mu.Lock()
	l := g.logins[r.PathValue("login_id")]
	var qr []byte
	if g.liveLoginLocked(l) && l.bound == nil {
		qr = l.qr
	}
	g.mu.Unlock()
	if len(qr) == 0 {
		a.writeCLI(w, r, id, 0, nil, errCLILoginGone)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(qr)
}

func (a *App) advanceLogin(w http.ResponseWriter, r *http.Request, id string, l *cliLogin, begin bool) {
	g := a.cli
	dir := g.slotDir(l.slot)
	var identity cliAuthStatus
	err := g.execute(r.Context(), nil, func(ctx context.Context) error {
		if begin {
			if err := os.Mkdir(dir, 0700); err != nil {
				return errCLIStore
			}
			l.ownsSlot = true
			if err := prepareCLIHome(dir); err != nil {
				return errCLIStore
			}
			pin, err := g.pinBinary()
			if err != nil {
				return err
			}
			l.pin = pin
		}
		if l.pin.token == "" {
			info, err := os.Lstat(l.pin.path)
			if err != nil || !sameCLIBinary(l.pin.source, info) {
				return errCLILoginGone
			}
		}
		if !l.authorized {
			phase := "--complete"
			if begin {
				phase = "--begin"
			}
			args := []string{"auth", "login", phase}
			if begin && l.force {
				args = append(args, "--force")
			}
			data, err := a.invokeCLI(ctx, l.pin.path, args, nil, dir)
			if err != nil {
				return err
			}
			var step struct {
				Status   string    `json:"status"`
				QRPath   string    `json:"qr_image_path"`
				Expires  time.Time `json:"expires_at"`
				Retry    int       `json:"retry_after_seconds"`
				Interval int       `json:"interval_seconds"`
			}
			if json.Unmarshal(data, &step) != nil {
				return errCLIBadResponse
			}
			switch step.Status {
			case "pending":
				var qr []byte
				if begin {
					qr, err = readLoginPNG(dir, step.QRPath)
					if err != nil || step.Expires.IsZero() {
						return errCLIBadResponse
					}
				}
				g.mu.Lock()
				if begin {
					l.qr = qr
				}
				if !step.Expires.IsZero() {
					l.expires = step.Expires.UTC()
				}
				l.interval = max(1, step.Retry, step.Interval)
				l.next = time.Now().Add(time.Duration(l.interval) * time.Second)
				g.mu.Unlock()
				return nil
			case "success":
				g.mu.Lock()
				l.authorized = true
				l.qr = nil
				// Confirmation consumes the QR. Identity verification and retries get their own deadline.
				l.expires = time.Now().Add(cliLoginLifetime)
				g.mu.Unlock()
			case "expired":
				return errCLILoginGone
			default:
				return errCLIBadResponse
			}
		}
		data, err := a.invokeCLI(ctx, l.pin.path, []string{"auth", "status"}, nil, dir)
		if err != nil {
			return err
		}
		identity, err = parseAuthStatus(data)
		return err
	})
	if err == nil && l.authorized {
		err = g.bindLogin(r.Context(), l, identity)
	}
	g.mu.Lock()
	l.busy = false
	if !g.liveLoginLocked(l) {
		err = errCLILoginGone
	}
	var view cliLoginView
	var status int
	if l.bound != nil {
		g.releasePin(l.pin)
		l.pin, l.qr = nil, nil
	}
	switch {
	case err == nil:
		g.armLoginTimerLocked(l)
		status, view = l.view(begin)
	case begin || errors.Is(err, errCLILoginGone) || errors.Is(err, errCLIAccountChanged) || errors.Is(err, errCLIWrongIdentity):
		g.dropLoginLocked(l)
	default:
		l.next = time.Now().Add(time.Duration(max(1, l.interval)) * time.Second)
		g.armLoginTimerLocked(l)
	}
	g.mu.Unlock()
	if view.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(view.RetryAfter))
	}
	a.writeCLI(w, r, id, status, view, err)
}

var errCLIWrongIdentity = &cliFailure{409, "cli_identity_mismatch", "扫码身份与预期账号不符或 CLI 未返回有效 open_id", "请核对抖音账号后重新扫码"}

func (g *cliGateway) bindLogin(ctx context.Context, l *cliLogin, identity cliAuthStatus) error {
	if !identity.LoggedIn || !validCLIAccountID(identity.OpenID) || (l.expected != nil && l.expected.AccountID != identity.OpenID) {
		return errCLIWrongIdentity
	}
	id := identity.OpenID
	wait, cancel := context.WithTimeout(ctx, cliQueueTimeout)
	defer cancel()
	for {
		g.mu.Lock()
		if !g.liveLoginLocked(l) {
			g.mu.Unlock()
			return errCLILoginGone
		}
		old := g.accounts[id]
		if old != nil {
			g.mu.Unlock()
			release, err := g.acquire(wait, old.gate, nil)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					g.metrics.cliBusy.Add(1)
					return errCLIBusy
				}
				return err
			}
			g.mu.Lock()
			if g.accounts[id] != old {
				g.mu.Unlock()
				release()
				continue
			}
			defer release()
		}
		defer g.mu.Unlock()
		if !g.liveLoginLocked(l) {
			return errCLILoginGone
		}
		if old != nil && old.Status == cliLogoutPending {
			return errCLILogoutPending
		}
		account := &cliAccount{cliAccountInfo: cliAccountInfo{AccountID: id, Status: identity.CredentialStatus, CheckedAt: time.Now().UTC()}, Slot: l.slot, gate: make(chan struct{}, 1)}
		if old != nil {
			account.RetiredSlots = append(slices.Clone(old.RetiredSlots), old.Slot)
		}
		g.accounts[id] = account
		if err := g.saveLocked(); err != nil {
			if old == nil {
				delete(g.accounts, id)
			} else {
				g.accounts[id] = old
			}
			return err
		}
		l.bound = account
		return g.finishRebindLocked(account)
	}
}

func readLoginPNG(dir, path string) ([]byte, error) {
	rel, err := filepath.Rel(dir, path)
	if err != nil || !filepath.IsLocal(rel) || !strings.EqualFold(filepath.Ext(rel), ".png") {
		return nil, errCLIBadResponse
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 512<<10 {
		return nil, errCLIBadResponse
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (512<<10)+1))
	if err != nil || len(data) > 512<<10 {
		return nil, errCLIBadResponse
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width > 2048 || cfg.Height > 2048 {
		return nil, errCLIBadResponse
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return nil, errCLIBadResponse
	}
	return data, nil
}
