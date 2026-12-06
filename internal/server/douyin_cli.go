package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type cliRequest struct {
	AccountID string          `json:"account_id"`
	LoginID   string          `json:"login_id"`
	Command   string          `json:"command"`
	Topic     string          `json:"topic"`
	Data      json.RawMessage `json:"data"`
	Options   json.RawMessage `json:"options"`
	DryRun    cliDryRun       `json:"dry_run"`
}

var cliCommands = []string{
	"help", "version", "auth login", "auth login --complete", "auth login --force", "auth status", "auth logout",
	"video list", "video text", "video parse", "user favorites", "self update --check", "self update",
}

func (q *cliRequest) normalizeCommand() error {
	switch q.Command {
	case "-v", "--version":
		q.Command = "version"
	case "-h", "--help":
		q.Command = "help"
	case "auth login --begin", "auth login --no-wait":
		q.Command = "auth login"
	case "auth login --begin --force", "auth login --no-wait --force":
		q.Command = "auth login --force"
	default:
		if topic, ok := strings.CutPrefix(q.Command, "help "); ok {
			if q.Topic != "" || topic == "" {
				return errors.New("请只提供一个帮助主题")
			}
			q.Command, q.Topic = "help", topic
		}
	}
	return nil
}

func builtinCLIHelpTopic(topic string) bool {
	if topic == "" {
		return true
	}
	for _, name := range cliCommands {
		if name != "version" && !strings.Contains(name, " --") && (name == topic || strings.HasPrefix(name, topic+" ")) {
			return true
		}
	}
	return false
}

// A duplicate command or account selector is ambiguous for logout and install requests.
func (q *cliRequest) UnmarshalJSON(raw []byte) error {
	type wireRequest cliRequest
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("CLI 请求必须是一个 JSON 对象")
	}
	return jsonv2.Unmarshal(raw, (*wireRequest)(q), jsonv2.RejectUnknownMembers(true))
}

type cliDryRun bool

func (d *cliDryRun) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*d = true
	case "false":
		*d = false
	default:
		return errors.New("dry_run 必须为 true 或 false")
	}
	return nil
}

func (q cliRequest) arguments() ([]string, error) {
	if !slices.Contains(cliCommands, q.Command) {
		return nil, errors.New("不支持此 CLI 命令")
	}
	if q.Topic != "" && q.Command != "help" {
		return nil, errors.New("topic 仅用于 help")
	}
	if (q.Command == "auth login --complete") != (q.LoginID != "") {
		return nil, errors.New("仅扫码确认命令需要 login_id")
	}
	args := strings.Fields(q.Command)
	switch q.Command {
	case "video list", "video text", "video parse", "user favorites":
		return q.businessArguments(args)
	}
	if len(q.Data) != 0 || len(q.Options) != 0 || q.DryRun {
		return nil, errors.New("该命令不接受 data、options 或预览模式")
	}
	switch q.Command {
	case "version":
		return []string{"--version"}, nil
	case "help", "self update", "self update --check", "auth login --complete":
		if q.AccountID != "" {
			return nil, errors.New("该命令不接受 account_id")
		}
	}
	if q.Command == "help" {
		if q.Topic != "" && !validCLITopicPath(q.Topic) {
			return nil, errors.New("未知帮助主题")
		}
		args = append(args, strings.Fields(q.Topic)...)
	}
	return args, nil
}

func (q cliRequest) businessArguments(args []string) ([]string, error) {
	if len(q.Options) != 0 {
		if len(q.Data) != 0 {
			return nil, errors.New("data 和 options 只能选一个")
		}
		flags, err := q.shortcutFlags()
		if err != nil {
			return nil, err
		}
		args = append(args, flags...)
	} else if len(q.Data) != 0 {
		if q.Data[0] != '{' {
			return nil, errors.New("data 必须是 JSON 对象")
		}
		// --data - reads JSON from stdin, preserving large IDs and keeping input out of argv.
		args = append(args, "--data", "-")
	}
	if q.DryRun {
		args = append(args, "--dry-run")
	}
	return args, nil
}

// Let the installed CLI apply its own shortcut defaults, including the pagination timestamp.
func (q cliRequest) shortcutFlags() ([]string, error) {
	var options map[string]json.RawMessage
	if err := jsonv2.Unmarshal(q.Options, &options); err != nil || options == nil {
		return nil, errors.New("options 必须为 JSON 对象，字段名不能重复")
	}
	list := q.Command == "video list" || q.Command == "user favorites"
	var args []string
	for _, name := range slices.Sorted(maps.Keys(options)) {
		raw := options[name]
		var value string
		switch {
		case list && (name == "count" || name == "min_time" || name == "max_time"), !list && name == "video_id":
			var number json.Number
			if json.Unmarshal(raw, &number) != nil {
				return nil, errors.New(name + " 必须是整数")
			}
			n, err := number.Int64()
			if err != nil {
				return nil, errors.New(name + " 必须是 64 位整数")
			}
			value = strconv.FormatInt(n, 10)
		case list && name == "extra", q.Command == "video list" && name == "type":
			if raw[0] != '"' || json.Unmarshal(raw, &value) != nil || strings.ContainsRune(value, 0) {
				return nil, errors.New(name + " 必须是有效字符串")
			}
		default:
			return nil, errors.New("该命令含有不支持的 options 字段")
		}
		args = append(args, "--"+strings.ReplaceAll(name, "_", "-")+"="+value)
	}
	return args, nil
}

func (a *App) handleCLIRun(w http.ResponseWriter, r *http.Request, requestID string) {
	var q cliRequest
	if !a.readAPIRequest(w, r, requestID, &q, "请提交含 command 字段的 JSON 对象，dry_run 可省略或填写 true / false") {
		return
	}
	if err := q.normalizeCommand(); err != nil {
		a.writeAPIError(w, requestID, http.StatusBadRequest, "invalid_cli_request", err.Error(), "请查看 CLI 接口文档")
		return
	}
	a.serveCLICommand(w, r, requestID, q)
}

func (a *App) serveCLICommand(w http.ResponseWriter, r *http.Request, requestID string, q cliRequest) {
	args, err := q.arguments()
	if err != nil {
		a.writeAPIError(w, requestID, http.StatusBadRequest, "invalid_cli_request", err.Error(), "请查看 CLI 接口文档")
		return
	}
	g := a.cli
	switch q.Command {
	case "help":
		if !builtinCLIHelpTopic(q.Topic) {
			catalog := a.installedCLICommands(r.Context())
			if help, ok := catalog.help[q.Topic]; ok {
				a.writeCLI(w, r, requestID, http.StatusOK, map[string]string{"help": help}, nil)
			} else if catalog.Status == "scanning" {
				a.writeCLI(w, r, requestID, 0, nil, errCLIDiscoveryPending)
			} else {
				a.writeAPIError(w, requestID, http.StatusBadRequest, "invalid_cli_request", "未知帮助主题", "请查看能力接口中的 CLI 命令列表")
			}
			return
		}
	case "auth login", "auth login --force":
		a.beginCLILogin(w, r, requestID, q.AccountID, q.Command == "auth login --force")
		return
	case "auth login --complete":
		a.completeCLILogin(w, r, requestID, q.LoginID)
		return
	case "auth logout":
		a.logoutCLIAccount(w, r, requestID, q.AccountID)
		return
	case "self update", "self update --check":
		if q.Command == "self update" && !a.allowCLIWrite(w, r, requestID) {
			return
		}
		state, err := a.runCLIUpdate(r.Context(), q.Command)
		a.writeCLI(w, r, requestID, http.StatusOK, state, err)
		return
	}
	var account *cliAccount
	var gate chan struct{}
	key := cliQueryKey{command: q.Command, preview: bool(q.DryRun)}
	if q.AccountID != "" || (q.Command != "version" && q.Command != "help" && !q.DryRun) {
		account, err = g.account(q.AccountID)
		if err != nil {
			a.writeCLI(w, r, requestID, 0, nil, err)
			return
		}
		gate, key.slot = account.gate, account.Slot
	}
	if len(q.Data) != 0 {
		data := jsontext.Value(q.Data)
		if err := data.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)); err != nil {
			a.writeAPIError(w, requestID, 400, "invalid_cli_arguments", "CLI 业务参数无效", "请检查 data 的编码及重复字段")
			return
		}
		q.Data = json.RawMessage(data)
		if q.Command == "video list" || q.Command == "user favorites" {
			var page struct {
				Count            int
				MaxTime, MinTime int64
			}
			if jsonv2.Unmarshal(q.Data, &page) != nil || page.Count < 1 || page.Count > 30 || page.MinTime < 0 || page.MaxTime <= page.MinTime {
				a.writeAPIError(w, requestID, 400, "invalid_cli_arguments", "列表分页需要 Count（1 至 30）和大于 MinTime 的 MaxTime", "作品使用毫秒，收藏使用微秒。省略整个 data 可使用 CLI 默认分页")
				return
			}
		}
	}
	if len(q.Data) != 0 {
		key.data = sha256.Sum256(q.Data)
	} else {
		key.data = sha256.Sum256([]byte(strings.Join(args, "\x00")))
	}
	data, err := a.queryCLI(r.Context(), key, func(ctx context.Context) (json.RawMessage, error) {
		var result json.RawMessage
		err := g.execute(ctx, gate, func(runCtx context.Context) error {
			var dir string
			if account != nil {
				if err := g.checkBinding(account); err != nil {
					return err
				}
				dir = g.slotDir(account.Slot)
			} else {
				var err error
				dir, err = os.MkdirTemp("", "douyin-cli-preview-*")
				if err != nil {
					return errCLIStore
				}
				defer os.RemoveAll(dir)
				if err := prepareCLIHome(dir); err != nil {
					return errCLIStore
				}
			}
			raw, err := a.invokeCLI(runCtx, g.binary, args, q.Data, dir)
			if err == nil && q.Command == "auth status" {
				returned, err := parseAuthStatus(raw)
				if err != nil {
					return err
				}
				if returned.OpenID != "" && returned.OpenID != account.AccountID {
					return errCLIAccountChanged
				}
				g.mu.Lock()
				previous := account.cliAccountInfo
				account.Status, account.CheckedAt = returned.CredentialStatus, time.Now().UTC()
				if err = g.saveLocked(); err != nil {
					account.cliAccountInfo = previous
				}
				g.mu.Unlock()
				if err != nil {
					return err
				}
				raw, err = json.Marshal(returned)
				if err != nil {
					return err
				}
			}
			result = raw
			return err
		})
		return result, err
	})
	a.writeCLI(w, r, requestID, http.StatusOK, data, err)
}

func prepareCLIHome(dir string) error {
	for _, name := range []string{"auth", "config", "tmp", "cache", "home"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			return err
		}
	}
	return nil
}

type cliAuthStatus struct {
	OpenID                  string   `json:"open_id,omitempty"`
	LoggedIn                bool     `json:"logged_in"`
	CredentialStatus        string   `json:"credential_status"`
	ExpiresAt               string   `json:"expires_at,omitempty"`
	RequiredScopes          []string `json:"required_scopes,omitempty"`
	MissingScopes           []string `json:"missing_scopes,omitempty"`
	RequestedScopes         []string `json:"requested_scopes,omitempty"`
	ScopeVerification       string   `json:"scope_verification,omitempty"`
	ReauthorizationRequired bool     `json:"reauthorization_required"`
	ReauthorizationReason   string   `json:"reauthorization_reason,omitempty"`
}

func parseAuthStatus(raw json.RawMessage) (cliAuthStatus, error) {
	var s cliAuthStatus
	if json.Unmarshal(raw, &s) != nil || s.CredentialStatus == "" {
		return s, errCLIBadResponse
	}
	return s, nil
}

func (a *App) invokeCLI(ctx context.Context, path string, args []string, input json.RawMessage, dir string) (json.RawMessage, error) {
	out, err := a.cli.run(ctx, path, args, input, dir)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return parseCLIResult(args[0], out, err)
}

func bundledCLIPath() (string, error) {
	service, err := os.Executable()
	if err != nil {
		return "", err
	}
	name := "douyin-open-cli"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(service), name), nil
}

func runCLIAt(ctx context.Context, path string, args []string, input json.RawMessage, dir string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	if dir != "" {
		cmd.Dir = dir
		config, cache := filepath.Join(dir, "config"), filepath.Join(dir, "cache")
		if (args[0] == "auth" || args[0] == "video" || args[0] == "user") && !slices.Contains(args, "--dry-run") && !slices.Equal(args, []string{"auth", "logout"}) {
			var err error
			cache, err = cliDeviceCache(path, dir)
			if err != nil {
				return nil, err
			}
		}
		tmp, home := filepath.Join(dir, "tmp"), filepath.Join(dir, "home")
		cmd.Env = append(cmd.Environ(), "DOUYIN_OPEN_CLI_AUTH_DIR="+filepath.Join(dir, "auth"),
			"DOUYIN_OPEN_CLI_CONFIG_DIR="+config,
			"TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache,
			"XDG_CONFIG_HOME="+config, "APPDATA="+config, "HOME="+home, "USERPROFILE="+home)
	}
	var out cliOutput
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	return out.buf.Bytes(), err
}

type cliOutput struct{ buf bytes.Buffer }

func (o *cliOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > 8<<20 {
		return 0, errors.New("CLI output exceeds 8 MiB")
	}
	return o.buf.Write(p)
}

func cliAuthSuggestion(fallback string) string {
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		return "请先查询 CLI 版本。随包的 1.0.12 在 Linux ARM64 上需要改用 Linux amd64 环境扫码和续期，其他版本请按对应的 SDK 支持情况授权"
	}
	return fallback
}

func parseCLIResult(command string, output []byte, runErr error) (json.RawMessage, error) {
	var failure *cliFailure
	if errors.As(runErr, &failure) {
		return nil, failure
	}
	// Windows reports ERROR_FILENAME_EXCED_RANGE when CreateProcess receives oversized arguments.
	if (command == "video" || command == "user") && (errors.Is(runErr, syscall.E2BIG) || runtime.GOOS == "windows" && errors.Is(runErr, syscall.Errno(206))) {
		return nil, &cliFailure{400, "invalid_cli_arguments", "快捷参数超过系统命令行长度限制", "请使用 data 通过标准输入提交完整业务参数"}
	}
	var pathErr *os.PathError
	if errors.Is(runErr, exec.ErrNotFound) || errors.As(runErr, &pathErr) {
		return nil, errCLIUnavailable
	}
	if command == "help" {
		if runErr == nil && bytes.Contains(output, []byte("Usage:")) {
			return json.Marshal(map[string]string{"help": strings.TrimSpace(string(output))})
		}
		return nil, errCLIBadResponse
	}
	if command == "--version" && runErr == nil {
		version, ok := strings.CutPrefix(strings.TrimSpace(string(output)), "douyin-open-cli version ")
		if ok && version != "" {
			return json.Marshal(map[string]string{"version": version})
		}
	}
	var result struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(output, &result) == nil {
		if runErr == nil && result.OK && len(result.Data) > 0 {
			return result.Data, nil
		}
		switch result.Error.Code {
		case "INVALID_ARGUMENT":
			return nil, &cliFailure{400, "invalid_cli_arguments", "CLI 业务参数无效", "请检查 data 的字段名、类型和取值"}
		case "AUTH_REQUIRED":
			return nil, &cliFailure{409, "cli_auth_required", "CLI 需要抖音账号授权", cliAuthSuggestion("请通过 POST /api/v1/cli/logins 扫码授权")}
		case "AUTH_QR_EXPIRED", "AUTH_LOGIN_EXPIRED":
			return nil, errCLILoginGone
		case "AUTH_DEVICE_UNAVAILABLE":
			hint := "请检查设备注册和网络连接，二维码有效时可继续确认"
			if runtime.GOOS == "linux" {
				hint = "请检查容器数据卷的 machine-id 和设备注册网络连接"
			}
			return nil, &cliFailure{502, "cli_device_unavailable", "抖音 CLI 无法获取设备身份", cliAuthSuggestion(hint)}
		case "AUTH_REFRESH_FAILED":
			return nil, &cliFailure{502, "cli_refresh_failed", "抖音 CLI 未能续期账号授权", cliAuthSuggestion("请检查服务网络及账号目录的写权限后重试")}
		}
	}
	return nil, errCLIBadResponse
}
