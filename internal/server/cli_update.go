package server

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	cliReleaseCDN = "https://lf-aihub.douyinpic.com/obj/developer/douyin-open-cli"
	maxCLIBytes   = 128 << 20
)

var cliReleaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

var cliReleaseClient = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
		return errors.New("无效的 CLI 下载重定向")
	}
	return nil
}}

type cliUpdateState struct {
	Current   string `json:"current_version"`
	Latest    string `json:"latest_version"`
	Available *bool  `json:"update_available"`
	Updated   bool   `json:"updated"`
}

func (a *App) watchCLIUpdates(ctx context.Context) {
	for ctx.Err() == nil {
		_, err := a.runCLIUpdate(ctx, "self update")
		if ctx.Err() != nil {
			return
		}
		delay := 24 * time.Hour
		if err != nil {
			delay = time.Hour
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// Scheduled and HTTP installations share the same in-flight operation.
func (a *App) runCLIUpdate(ctx context.Context, command string) (json.RawMessage, error) {
	return a.queryCLI(ctx, cliQueryKey{command: command}, func(ctx context.Context) (json.RawMessage, error) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		state, err := a.updateCLI(ctx, a.cli.binary, cliReleaseClient, cliReleaseCDN, command == "self update")
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			a.logger.Warn("抖音开放 CLI 更新检查或安装失败", "err", err)
			var known *cliFailure
			if errors.As(err, &known) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil, err
			}
			return nil, &cliFailure{502, "cli_update_failed", "CLI 更新检查或安装失败", "请检查官方发行源连接、程序目录写权限和服务日志"}
		}
		if state.Updated {
			a.logger.Info("抖音开放 CLI 已更新", "version", state.Current)
		}
		return json.Marshal(state)
	})
}

func (a *App) updateCLI(ctx context.Context, path string, client *http.Client, cdn string, install bool) (cliUpdateState, error) {
	original, err := os.Lstat(path)
	if err != nil {
		return cliUpdateState{}, fmt.Errorf("%w: %w", errCLIUnavailable, err)
	}
	if !original.Mode().IsRegular() {
		return cliUpdateState{}, errors.New("随包 CLI 必须为普通文件")
	}
	probe := func(path string, args ...string) ([]byte, error) {
		var out []byte
		err := a.cli.execute(ctx, nil, func(runCtx context.Context) error {
			var err error
			out, err = a.cli.run(runCtx, path, args, nil, "")
			if runCtx.Err() != nil {
				return runCtx.Err()
			}
			return err
		})
		return out, err
	}
	out, err := probe(path, "self", "update", "--check")
	if err != nil {
		return cliUpdateState{}, fmt.Errorf("检查 CLI 版本: %w", err)
	}
	var check struct {
		OK   bool           `json:"ok"`
		Data cliUpdateState `json:"data"`
	}
	if err := json.Unmarshal(out, &check); err != nil || !check.OK || check.Data.Available == nil || check.Data.Updated {
		return cliUpdateState{}, errors.New("无效的 CLI 版本检查结果")
	}
	version := check.Data.Latest
	if len(check.Data.Current) > 128 || !cliReleaseVersion.MatchString(check.Data.Current) || len(version) > 128 || !cliReleaseVersion.MatchString(version) {
		return cliUpdateState{}, errors.New("无效的 CLI 更新版本号")
	}
	if *check.Data.Available && version == check.Data.Current {
		return cliUpdateState{}, errors.New("CLI 版本相同却报告有更新")
	}
	if !install || !*check.Data.Available {
		return check.Data, nil
	}
	stage, err := os.MkdirTemp(filepath.Dir(path), ".douyin-cli-update-*")
	if err != nil {
		return cliUpdateState{}, err
	}
	defer os.Remove(stage)
	next := filepath.Join(stage, filepath.Base(path))
	defer os.Remove(next)
	if err := downloadCLI(ctx, client, cdn, version, next); err != nil {
		return cliUpdateState{}, err
	}
	if err := os.Chmod(next, original.Mode().Perm()); err != nil {
		return cliUpdateState{}, err
	}
	out, err = probe(next, "--version")
	if err != nil {
		return cliUpdateState{}, fmt.Errorf("新版 CLI 启动失败: %w", err)
	}
	if strings.TrimSpace(string(out)) != "douyin-open-cli version "+version {
		return cliUpdateState{}, fmt.Errorf("新版 CLI 版本校验失败 (%s)", version)
	}

	// Only the final replacement must wait for a running Windows executable to close.
	resume, err := a.cli.pauseExecutions(ctx)
	if err != nil {
		return cliUpdateState{}, err
	}
	defer resume()
	if err := ctx.Err(); err != nil {
		return cliUpdateState{}, err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return cliUpdateState{}, err
	}
	if !sameCLIBinary(original, current) {
		return cliUpdateState{}, errors.New("检查期间 CLI 文件已被更换")
	}
	if a.cli.pinnedInPlace(path) {
		a.metrics.cliBusy.Add(1)
		return cliUpdateState{}, errCLIBusy
	}
	if err := os.Rename(next, path); err != nil {
		return cliUpdateState{}, err
	}
	if path == a.cli.binary {
		a.startCLIDiscovery()
	}
	check.Data.Current = version
	check.Data.Updated = true
	*check.Data.Available = false
	return check.Data, nil
}

func downloadCLI(ctx context.Context, client *http.Client, cdn, version, destination string) error {
	name := fmt.Sprintf("douyin-open-cli-%s-%s-%s", version, runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name += ".zip"
	} else {
		name += ".tar.gz"
	}
	var manifest bytes.Buffer
	if err := fetchCLIFile(ctx, client, cdn+"/SHA256SUMS-"+version, &manifest, 64<<10); err != nil {
		return err
	}
	var expected []byte
	for line := range strings.Lines(manifest.String()) {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == name {
			digest, err := hex.DecodeString(fields[0])
			if err != nil || len(digest) != sha256.Size || expected != nil {
				return errors.New("无效或重复的 CLI SHA-256 记录")
			}
			expected = digest
		}
	}
	if expected == nil {
		return fmt.Errorf("校验清单缺少 %s", name)
	}
	archive, err := os.Create(filepath.Join(filepath.Dir(destination), "release.archive"))
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	hash := sha256.New()
	if err := fetchCLIFile(ctx, client, cdn+"/"+name, io.MultiWriter(archive, hash), maxCLIBytes); err != nil {
		return err
	}
	if !bytes.Equal(hash.Sum(nil), expected) {
		return errors.New("CLI 压缩包 SHA-256 校验失败")
	}
	binary, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer binary.Close()
	if err := extractCLI(archive, binary, filepath.Base(destination)); err != nil {
		return err
	}
	if err := binary.Sync(); err != nil {
		return err
	}
	return binary.Close()
}

func fetchCLIFile(ctx context.Context, client *http.Client, url string, dst io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("获取 %s: HTTP %d", req.URL.Path, resp.StatusCode)
	}
	return copyCLIFile(dst, resp.Body, limit)
}

func copyCLIFile(dst io.Writer, src io.Reader, limit int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if n > limit {
		return errors.New("CLI 更新文件超过大小限制")
	}
	return err
}

func extractCLI(archive *os.File, dst io.Writer, name string) error {
	if strings.HasSuffix(name, ".exe") {
		info, err := archive.Stat()
		if err != nil {
			return err
		}
		z, err := zip.NewReader(archive, info.Size())
		if err != nil {
			return err
		}
		for _, f := range z.File {
			if f.Name != name || !f.Mode().IsRegular() {
				continue
			}
			r, err := f.Open()
			if err != nil {
				return err
			}
			defer r.Close()
			return copyCLIFile(dst, r, maxCLIBytes)
		}
	} else {
		if _, err := archive.Seek(0, io.SeekStart); err != nil {
			return err
		}
		gz, err := gzip.NewReader(archive)
		if err != nil {
			return err
		}
		defer gz.Close()
		tr := tar.NewReader(io.LimitReader(gz, 2*maxCLIBytes))
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if h.Name == name && h.Typeflag == tar.TypeReg {
				return copyCLIFile(dst, tr, maxCLIBytes)
			}
		}
	}
	return fmt.Errorf("压缩包缺少程序 %s", name)
}
