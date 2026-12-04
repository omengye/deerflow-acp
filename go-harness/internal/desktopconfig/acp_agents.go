package desktopconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"

	acpclient "github.com/omengye/deerflow-acp/go-harness/internal/acp/client"
	"github.com/omengye/deerflow-acp/go-harness/internal/launch"
)

const disabledRevision = "disabled"

var externalAgentName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

type agentRow struct {
	Name        string   `json:"name"`
	Enabled     bool     `json:"enabled"`
	Command     string   `json:"command"`
	Args        []string `json:"args"`
	Workspace   string   `json:"workspace_mode"`
	Description string   `json:"description"`
}

func (s service) agentFile() string { return filepath.Join(s.userData, "config", "acp-agents.json") }

func (s service) agentEntries() (map[string]launch.ACPAgentEntry, string, error) {
	entries, revision, err := launch.ReadACPAgentEntries(s.agentFile())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]launch.ACPAgentEntry{}, "", nil
	}
	return entries, revision, err
}

func agyCommand() string {
	path, err := exec.LookPath("agy")
	if err == nil && filepath.IsAbs(path) {
		return path
	}
	if local := os.Getenv("LOCALAPPDATA"); runtime.GOOS == "windows" && filepath.IsAbs(local) {
		path = filepath.Join(local, "agy", "bin", "agy.exe")
		if stat, err := os.Stat(path); err == nil && stat.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

func agentRows(entries map[string]launch.ACPAgentEntry) []agentRow {
	rows := make([]agentRow, 0, len(entries)+1)
	for id, entry := range entries {
		mode := string(entry.WorkspaceMode)
		if mode == "" {
			mode = "isolated"
		}
		rows = append(rows, agentRow{Name: id, Enabled: entry.Active(), Command: entry.Command, Args: append([]string{}, entry.Args...), Workspace: mode, Description: entry.Description})
	}
	if _, ok := entries["agy"]; !ok && len(entries) < 16 {
		rows = append(rows, agentRow{Name: "agy", Command: agyCommand(), Args: []string{"acp"}, Workspace: "session", Description: "Antigravity CLI"})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Name == "agy" {
			return rows[j].Name != "agy"
		}
		return rows[j].Name != "agy" && rows[i].Name < rows[j].Name
	})
	return rows
}

func activeRevision(entries map[string]launch.ACPAgentEntry, revision string) string {
	for _, entry := range entries {
		if entry.Active() {
			return revision
		}
	}
	return disabledRevision
}

func (s service) externalAgentPolicy(policy map[string]any) (map[string]any, error) {
	entries, revision, err := s.agentEntries()
	if err != nil {
		return nil, err
	}
	if activeRevision(entries, revision) != disabledRevision {
		policy["acp_agents_config"] = s.agentFile()
	}
	return policy, nil
}

// Only public launch fields reach the settings UI. Preserve private env and
// timeout values while editing the same executable and argument identity.
func prepareAgentRows(rows []agentRow, previous map[string]launch.ACPAgentEntry) (map[string]launch.ACPAgentEntry, error) {
	entries := make(map[string]launch.ACPAgentEntry, len(rows))
	if len(rows) > 16 {
		return nil, errors.New("外部 ACP 智能体最多 16 个")
	}
	for _, row := range rows {
		if !externalAgentName.MatchString(row.Name) {
			return nil, errors.New("ACP 标识必须以字母开头，最多 64 个字母、数字、连字符或下划线")
		}
		if _, exists := entries[row.Name]; exists {
			return nil, fmt.Errorf("ACP 标识重复：%s", row.Name)
		}
		if row.Workspace != "session" && row.Workspace != "isolated" {
			return nil, fmt.Errorf("ACP 工作目录策略无效：%s", row.Name)
		}
		if row.Command != "" && (!filepath.IsAbs(row.Command) || strings.ContainsRune(row.Command, 0)) {
			return nil, fmt.Errorf("ACP 程序必须为绝对路径：%s", row.Name)
		}
		if row.Enabled {
			if info, err := os.Stat(row.Command); err != nil || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("找不到 ACP 程序：%s", row.Name)
			}
		}
		if len(row.Args) > 128 || len(row.Description) > 512 {
			return nil, fmt.Errorf("ACP 参数或描述过长：%s", row.Name)
		}
		for _, arg := range row.Args {
			if len(arg) > 8192 || strings.ContainsRune(arg, 0) {
				return nil, fmt.Errorf("无效的 ACP 参数：%s", row.Name)
			}
		}
		entry := previous[row.Name]
		if len(entry.Env) > 0 && (entry.Command != row.Command || !equalArguments(entry.Args, row.Args)) {
			return nil, fmt.Errorf("请先移除 %s 私有环境变量，或添加另一个标识再更换程序或参数", row.Name)
		}
		entry.Command, entry.Args, entry.Description = row.Command, row.Args, row.Description
		if row.Workspace == "session" {
			entry.WorkspaceMode = "session"
		} else if entry.WorkspaceMode != "" {
			entry.WorkspaceMode = "isolated"
		}
		enabled := row.Enabled
		entry.Enabled = &enabled
		entries[row.Name] = entry
	}
	return entries, nil
}

func equalArguments(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Called under the same lock as the YAML settings save. An unedited sidecar
// and omitted fields from older clients never cause a filesystem write.
func (s service) prepareAgentSave(doc map[string]any) ([]byte, error) {
	field, present := doc["external_agents"]
	if !present {
		return nil, nil
	}
	previous, revision, err := s.agentEntries()
	if err != nil {
		return nil, err
	}
	if doc["external_agents_revision"] != revision {
		return nil, errors.New("外部 ACP 配置已变化，请重新加载后保存")
	}
	body, err := json.Marshal(field)
	if err != nil {
		return nil, err
	}
	var rows []agentRow
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&rows); err != nil || rows == nil {
		return nil, errors.New("外部 ACP 智能体列表格式无效")
	}
	if reflect.DeepEqual(rows, agentRows(previous)) {
		return nil, nil
	}
	entries, err := prepareAgentRows(rows, previous)
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(raw)+1 > 1<<20 {
		return nil, errors.New("外部 ACP 配置超过 1 MiB")
	}
	return append(raw, '\n'), nil
}

func (s service) probeAgent(raw json.RawMessage) (any, error) {
	var row agentRow
	if err := decodeRequest(raw, &row); err != nil {
		return nil, err
	}
	row.Enabled = true
	saved, _, err := s.agentEntries()
	if err != nil {
		return nil, err
	}
	// The management API accepts a selection, not authority to run a new
	// executable. Permit the saved command (or the detected agy preset).
	authorized := false
	for _, candidate := range agentRows(saved) {
		if row.Name == candidate.Name && row.Command == candidate.Command && equalArguments(row.Args, candidate.Args) {
			authorized = true
			break
		}
	}
	if !authorized {
		return nil, errors.New("请先保存该 ACP 程序和启动参数，再测试连接")
	}
	entries, err := prepareAgentRows([]agentRow{row}, saved)
	if err != nil {
		return nil, err
	}
	agents, err := launch.ActiveACPAgents(entries)
	if err != nil {
		return nil, err
	}
	config := agents[row.Name]
	savedConfig, err := readYAML(s.config)
	if err != nil {
		return nil, err
	}
	policy, err := s.probeNetworkConfig(nil, savedConfig)
	if err != nil {
		return nil, err
	}
	workspace, err := os.MkdirTemp("", "deerflow-acp-probe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workspace)
	return acpclient.Probe(context.Background(), acpclient.Config{Command: config.Command, Args: config.Args, Env: config.Env, Network: policy}, workspace)
}
