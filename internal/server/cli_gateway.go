package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultCLIConcurrency = 8
	cliMaxQueue           = 32
	cliQueueTimeout       = 2 * time.Second
	cliRunTimeout         = 30 * time.Second
)

type cliFailure struct {
	status              int
	code, message, hint string
}

func (e *cliFailure) Error() string { return e.message }

var (
	errCLIBusy           = &cliFailure{503, "cli_busy", "CLI 等待队列已满或等待超时", "请按 Retry-After 重试"}
	errCLIUnavailable    = &cliFailure{503, "cli_unavailable", "无法启动抖音开放 CLI", "请检查服务程序同目录的 CLI 文件、架构和执行权限"}
	errCLIStore          = &cliFailure{503, "cli_store_unavailable", "CLI 账号存储不可用", "请检查目录权限、可用空间及是否被另一个服务实例占用"}
	errCLIAccountMissing = &cliFailure{404, "cli_account_not_found", "账号尚未登记", "请先通过扫码接口登记账号"}
	errCLIAccountChanged = &cliFailure{409, "cli_account_changed", "账号绑定已变更", "请核对账号后重新请求"}
	errCLILoginGone      = &cliFailure{410, "cli_login_gone", "扫码会话已失效", "请重新发起扫码"}
	errCLIBadResponse    = &cliFailure{502, "cli_failed", "抖音开放 CLI 调用失败", "请在服务所在环境检查 CLI 状态"}
)

type cliGateway struct {
	root, binary string
	slots, queue chan struct{}
	switching    chan struct{}
	run          func(context.Context, string, []string, json.RawMessage, string) ([]byte, error)
	metrics      *apiMetrics

	mu        sync.Mutex
	lock      *os.File
	closed    bool
	work      sync.WaitGroup
	accounts  map[string]*cliAccount
	logins    map[string]*cliLogin
	calls     map[cliQueryKey]*cliCall
	discovery *cliDiscoveryScan

	pinMu sync.Mutex
	pin   *cliPin
}

// The image sets this at build time; explicit account directories always take precedence.
var defaultCLIAccountsDir string

func validateCLIConcurrency(n int) error {
	if n < 1 || n > 64 {
		return errors.New("api.cli_concurrency 必须在 1 到 64 之间")
	}
	return nil
}

func newCLIGateway(cfg APIConfig, metrics *apiMetrics) (*cliGateway, error) {
	n := cfg.CLIConcurrency
	if n == 0 {
		n = defaultCLIConcurrency
	}
	if err := validateCLIConcurrency(n); err != nil {
		return nil, err
	}
	binary, err := bundledCLIPath()
	if err != nil {
		return nil, err
	}
	return &cliGateway{root: cfg.CLIAccountsDir, binary: binary, run: runCLIAt, metrics: metrics,
		slots: make(chan struct{}, n), queue: make(chan struct{}, cliMaxQueue), switching: make(chan struct{}, 1),
		accounts: make(map[string]*cliAccount), logins: make(map[string]*cliLogin), calls: make(map[cliQueryKey]*cliCall)}, nil
}

func (a *App) cliRoute(handler apiRequestHandler) apiRequestHandler {
	return func(w http.ResponseWriter, r *http.Request, id string) {
		g := a.cli
		g.mu.Lock()
		if g.closed {
			g.mu.Unlock()
			a.writeCLI(w, r, id, 0, nil, errCLIUnavailable)
			return
		}
		g.work.Add(1)
		g.mu.Unlock()
		defer g.work.Done()
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(a.ctx, cancel)
		defer stop()
		defer cancel()
		handler(w, r.WithContext(ctx), id)
	}
}

var cliWriteOrigins = http.NewCrossOriginProtection()

// Keyless installs and account changes also accept ordinary non-browser HTTP clients.
func (a *App) allowCLIWrite(w http.ResponseWriter, r *http.Request, id string) bool {
	if strings.TrimSpace(a.config.API.Key) == "" && cliWriteOrigins.Check(r) != nil {
		a.writeAPIError(w, id, http.StatusForbidden, "cross_origin_denied", "浏览器跨站请求不能修改网关状态", "请通过同源页面或后端调用")
		return false
	}
	return true
}

func (g *cliGateway) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.work.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, login := range g.logins {
		g.dropLoginLocked(login)
	}
	if g.lock != nil {
		g.lock.Close()
		g.lock = nil
	}
}

// Wait for the account before reserving a process. A hot account cannot consume every slot.
func (g *cliGateway) acquire(ctx context.Context, gate, slots chan struct{}) (func(), error) {
	started := time.Now()
	wait, cancel := context.WithTimeout(ctx, cliQueueTimeout)
	defer cancel()
	queued := false
	take := func(ch chan struct{}) bool {
		if ch == nil {
			return true
		}
		select {
		case ch <- struct{}{}:
			return true
		default:
		}
		if !queued {
			select {
			case g.queue <- struct{}{}:
				queued = true
			default:
				return false
			}
		}
		select {
		case ch <- struct{}{}:
			return true
		case <-wait.Done():
			return false
		}
	}
	accountHeld := take(gate)
	acquired := accountHeld && take(slots)
	release := func() {
		if acquired && slots != nil {
			<-slots
		}
		if accountHeld && gate != nil {
			<-gate
		}
	}
	if queued {
		<-g.queue
	}
	g.metrics.cliWaitNanos.Add(uint64(time.Since(started)))
	g.metrics.cliWaitCount.Add(1)
	if !acquired || wait.Err() != nil {
		release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		g.metrics.cliBusy.Add(1)
		return nil, errCLIBusy
	}
	return release, nil
}

func (g *cliGateway) execute(ctx context.Context, gate chan struct{}, fn func(context.Context) error) error {
	release, err := g.acquire(ctx, gate, g.slots)
	if err != nil {
		return err
	}
	defer release()
	g.metrics.cliRunning.Add(1)
	begin := time.Now()
	defer func() {
		g.metrics.cliRunning.Add(-1)
		g.metrics.cliRunNanos.Add(uint64(time.Since(begin)))
		g.metrics.cliRunCount.Add(1)
	}()
	runCtx, stop := context.WithTimeout(ctx, cliRunTimeout)
	defer stop()
	return fn(runCtx)
}

// Reserve every execution slot for the final rename. New calls wait in the normal bounded queue.
func (g *cliGateway) pauseExecutions(ctx context.Context) (func(), error) {
	select {
	case g.switching <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	held := 0
	resume := func() {
		for range held {
			<-g.slots
		}
		<-g.switching
	}
	for held < cap(g.slots) {
		select {
		case g.slots <- struct{}{}:
			held++
		case <-ctx.Done():
			resume()
			return nil, ctx.Err()
		}
	}
	return resume, nil
}

type cliQueryKey struct {
	slot, command string
	preview       bool
	data          [sha256.Size]byte
}

type cliCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	data    json.RawMessage
	err     error
}

func (a *App) queryCLI(ctx context.Context, key cliQueryKey, fn func(context.Context) (json.RawMessage, error)) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := a.cli
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil, errCLIUnavailable
	}
	call := g.calls[key]
	if call == nil {
		runCtx, cancel := context.WithCancel(a.ctx)
		call = &cliCall{done: make(chan struct{}), cancel: cancel}
		g.calls[key] = call
		g.work.Add(1)
		go func() {
			defer g.work.Done()
			defer cancel()
			data, err := fn(runCtx)
			g.mu.Lock()
			call.data, call.err = data, err
			if g.calls[key] == call {
				delete(g.calls, key)
			}
			close(call.done)
			g.mu.Unlock()
		}()
	} else {
		g.metrics.cliMerged.Add(1)
	}
	call.waiters++
	g.mu.Unlock()
	select {
	case <-call.done:
		return call.data, call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters == 0 && g.calls[key] == call {
			delete(g.calls, key)
			call.cancel()
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (a *App) writeCLI(w http.ResponseWriter, r *http.Request, id string, status int, data any, err error) {
	if err == nil {
		a.writeAPIJSONCached(w, r, id, status, data, 0)
		return
	}
	failure := errCLIBadResponse
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		failure = &cliFailure{504, "cli_timeout", "CLI 调用已超时或取消", "请稍后重试"}
	} else {
		var known *cliFailure
		if errors.As(err, &known) {
			failure = known
		}
	}
	a.writeAPIError(w, id, failure.status, failure.code, failure.message, failure.hint)
}
