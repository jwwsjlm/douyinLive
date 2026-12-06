package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// One immutable help tree belongs to one installed executable. HTTP execution keeps its own command mapping.
type cliCommandCatalog struct {
	Status      string   `json:"status"`
	Version     string   `json:"version,omitempty"`
	Commands    []string `json:"commands"`
	NewCommands []string `json:"new_commands"`
	help        map[string]string
}

type cliDiscoveryScan struct {
	source  os.FileInfo
	done    chan struct{}
	cancel  context.CancelFunc
	retryAt time.Time
	catalog *cliCommandCatalog
}

var (
	cliTopicPart           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	errCLIHelpFormat       = errors.New("CLI 帮助格式不受支持")
	errCLIDiscoveryPending = &cliFailure{503, "cli_discovery_pending", "正在读取当前 CLI 的命令列表", "请按 Retry-After 重试"}
)

const (
	maxCLITopicDepth = 8
	maxCLIHelpTopics = 512
	maxCLIHelpBytes  = 4 << 20
)

func validCLITopicPath(topic string) bool {
	if len(topic) > maxCLITopicDepth*65 {
		return false
	}
	parts := strings.Split(topic, " ")
	if len(parts) > maxCLITopicDepth {
		return false
	}
	for _, part := range parts {
		if !cliTopicPart.MatchString(part) {
			return false
		}
	}
	return true
}

func sameCLIBinary(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func emptyCLICatalog(status string) cliCommandCatalog {
	return cliCommandCatalog{Status: status, Commands: []string{}, NewCommands: []string{}}
}

// Called at startup, after installation, and on lookup to also notice manual replacements.
func (a *App) startCLIDiscovery() *cliDiscoveryScan {
	g := a.cli
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || a.ctx.Err() != nil {
		return nil
	}
	info, err := os.Lstat(g.binary)
	if prev := g.discovery; prev != nil {
		if err == nil && sameCLIBinary(prev.source, info) && (prev.retryAt.IsZero() || time.Now().Before(prev.retryAt)) {
			return prev
		}
		prev.cancel()
		g.discovery = nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	ctx, cancel := context.WithTimeout(a.ctx, time.Minute)
	scan := &cliDiscoveryScan{source: info, done: make(chan struct{}), cancel: cancel}
	g.discovery = scan
	g.work.Go(func() {
		defer cancel()
		catalog, err := g.readCLIHelpTree(ctx)
		g.mu.Lock()
		current, statErr := os.Lstat(g.binary)
		currentScan := g.discovery == scan && statErr == nil && sameCLIBinary(info, current)
		if currentScan {
			if err != nil {
				catalog = emptyCLICatalog("unavailable")
				scan.retryAt = time.Now().Add(time.Minute)
			}
			scan.catalog = &catalog
		}
		close(scan.done)
		g.mu.Unlock()
		if currentScan && err != nil && a.ctx.Err() == nil {
			a.logger.Warn("抖音 CLI 命令发现失败", "err", err)
		} else if currentScan && len(catalog.NewCommands) > 0 {
			a.logger.Info("发现新的抖音 CLI 命令", "version", catalog.Version, "commands", catalog.NewCommands)
		}
	})
	return scan
}

func (a *App) installedCLICommands(ctx context.Context) cliCommandCatalog {
	wait, cancel := context.WithTimeout(ctx, cliQueueTimeout)
	defer cancel()
	for wait.Err() == nil {
		scan := a.startCLIDiscovery()
		if scan == nil {
			return emptyCLICatalog("unavailable")
		}
		select {
		case <-scan.done:
			if scan.catalog != nil {
				return *scan.catalog
			}
			// The executable changed mid-scan. Join discovery for its replacement.
		case <-wait.Done():
		}
	}
	return emptyCLICatalog("scanning")
}

func (g *cliGateway) readCLIHelpTree(ctx context.Context) (cliCommandCatalog, error) {
	var catalog cliCommandCatalog
	dir, err := os.MkdirTemp("", "douyin-cli-help-*")
	if err != nil {
		return catalog, err
	}
	defer os.RemoveAll(dir)
	if err := prepareCLIHome(dir); err != nil {
		return catalog, err
	}
	probe := func(args []string) (string, error) {
		var out []byte
		err := g.execute(ctx, nil, func(runCtx context.Context) error {
			var err error
			out, err = g.run(runCtx, g.binary, args, nil, dir)
			return err
		})
		if err != nil {
			return "", err
		}
		if len(out) > 256<<10 {
			return "", errors.New("CLI 帮助内容过大")
		}
		return strings.TrimSpace(string(out)), nil
	}
	version, err := probe([]string{"--version"})
	if err != nil {
		return catalog, err
	}
	version, ok := strings.CutPrefix(version, "douyin-open-cli version ")
	if !ok || len(version) > 128 || !cliReleaseVersion.MatchString(version) {
		return catalog, errors.New("无法识别 CLI 版本")
	}
	catalog = emptyCLICatalog("ready")
	catalog.Version = version
	catalog.help = make(map[string]string)
	topics := []string{""}
	totalBytes := 0
	for i := 0; i < len(topics); i++ {
		topic := topics[i]
		body, err := probe(append([]string{"help"}, strings.Fields(topic)...))
		if err != nil {
			return catalog, err
		}
		totalBytes += len(body)
		if totalBytes > maxCLIHelpBytes {
			return catalog, errors.New("CLI 命令帮助总量超出上限")
		}
		children, err := cliHelpChildren(body, topic)
		if err != nil {
			return catalog, fmt.Errorf("读取帮助 %q: %w", topic, err)
		}
		catalog.help[topic] = body
		if len(children) == 0 {
			catalog.Commands = append(catalog.Commands, topic)
			if !slices.Contains(cliCommands, topic) {
				catalog.NewCommands = append(catalog.NewCommands, topic)
			}
		}
		if len(topics)+len(children) > maxCLIHelpTopics {
			return catalog, errors.New("CLI 帮助主题数超出上限")
		}
		topics = append(topics, children...)
	}
	slices.Sort(catalog.Commands)
	slices.Sort(catalog.NewCommands)
	return catalog, nil
}

// Cobra can return root help and exit successfully for an unknown topic. Verify the usage path.
func cliHelpChildren(body, topic string) ([]string, error) {
	path := strings.Fields(topic)
	var section, indent string
	var hasUsage, hasList, groupUsage bool
	var children []string
	for line := range strings.Lines(body) {
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "Usage:":
			section = "usage"
		case line == "Available Commands:":
			section, hasList = "children", true
		case line == "" || (line[0] != ' ' && line[0] != '\t'):
			section = ""
		case section == "usage":
			fields := strings.Fields(line)
			if len(fields) <= len(path) || strings.TrimSuffix(fields[0], ".exe") != "douyin-open-cli" || !slices.Equal(fields[1:1+len(path)], path) {
				return nil, errCLIHelpFormat
			}
			hasUsage = true
			groupUsage = groupUsage || fields[len(fields)-1] == "[command]"
		case section == "children":
			row := strings.TrimLeft(line, " \t")
			prefix := line[:len(line)-len(row)]
			if indent == "" {
				indent = prefix
			}
			if prefix != indent && strings.HasPrefix(prefix, indent) {
				continue // A wrapped description is not a command.
			}
			fields := strings.Fields(row)
			if prefix != indent || len(fields) == 0 {
				return nil, errCLIHelpFormat
			}
			child := strings.TrimPrefix(topic+" "+fields[0], " ")
			if len(children) >= maxCLIHelpTopics || !validCLITopicPath(child) || slices.Contains(children, child) {
				return nil, errCLIHelpFormat
			}
			children = append(children, child)
		}
	}
	if !hasUsage || (topic == "" || hasList || groupUsage && topic != "help") && len(children) == 0 {
		return nil, errCLIHelpFormat
	}
	return children, nil
}
