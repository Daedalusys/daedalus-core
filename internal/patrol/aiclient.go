// aiclient.go generates the temporary config for this round's AI client (opencode by default).
//
// The client config is an **overlay layer**: the file pointed to by OPENCODE_CONFIG is
// layered on top of the global config rather than replacing it. So deny-all must be
// written here (rules match in order, later wins); do not rely on the global config
// having no other allow. The round token is written only to the round directory (0600);
// model credentials live in the client's own auth.json and are not copied here.
package patrol

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// aiServerName is the gateway's server name in the client config; action name = <server>_<tool> (see ActionName).
	aiServerName = "patrol-node"
	// aiConfigName / aiConfigMode: the config holds this round's token and matches the round
	// directory's lifetime and machine-local unreadability.
	aiConfigName = "opencode.json"
	aiConfigMode = 0o600

	aiConfigSchema = "https://opencode.ai/config.json"
	// aiGlobalConfigRel is the global config's location relative to the user config dir:
	// model config is inherited from here.
	aiGlobalConfigRel = "opencode/opencode.json"
)

// ActionName joins "server name + tool name" into a client action name: anything other
// than letters, digits, _, - is replaced with _, keeping - and _.
//
// For server name patrol-node the tool action name is patrol-node_report_finding, not
// patrol_node_report_finding — a rule with the wrong prefix matches nothing and the
// client gets blocked by deny-all.
func ActionName(server, tool string) string {
	return normalizeActionPart(server) + "_" + normalizeActionPart(tool)
}

func allowRule() string { return normalizeActionPart(aiServerName) + "_*" }

func normalizeActionPart(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

type aiPermissionRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

type aiServerConfig struct {
	Type     string            `json:"type"`
	URL      string            `json:"url"`
	OAuth    bool              `json:"oauth"`
	CodeMode bool              `json:"codemode"`
	Headers  map[string]string `json:"headers"`
}

type aiMCPConfig struct {
	Servers map[string]aiServerConfig `json:"servers"`
}

type aiClientConfig struct {
	Schema      string             `json:"$schema"`
	Permissions []aiPermissionRule `json:"permissions"`
	MCP         aiMCPConfig        `json:"mcp"`
	Model       string             `json:"model,omitempty"`
	SmallModel  string             `json:"small_model,omitempty"`
	Provider    json.RawMessage    `json:"provider,omitempty"`
}

// WriteAIClientConfig writes this round's client config under dir and returns the config path (for OPENCODE_CONFIG).
func WriteAIClientConfig(dir, endpoint, token string) (string, error) {
	cfg := aiClientConfig{
		Schema: aiConfigSchema,
		Permissions: []aiPermissionRule{
			{Action: "*", Resource: "*", Effect: "deny"},
			{Action: allowRule(), Resource: "*", Effect: "allow"},
		},
		MCP: aiMCPConfig{Servers: map[string]aiServerConfig{
			aiServerName: {
				Type:     "remote",
				URL:      endpoint,
				OAuth:    false,
				CodeMode: false,
				Headers:  map[string]string{"Authorization": "Bearer " + token},
			},
		}},
	}
	if err := mergeGlobalAIConfig(&cfg); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", fmt.Errorf("序列化 AI 客户端配置失败: %w", err)
	}

	path := filepath.Join(dir, aiConfigName)
	// Create the file at 0600 before writing: WriteFile does not tighten an existing file's mode.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, aiConfigMode)
	if err != nil {
		return "", fmt.Errorf("创建 AI 客户端配置 %s 失败: %w", path, err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("写入 AI 客户端配置 %s 失败: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("关闭 AI 客户端配置 %s 失败: %w", path, err)
	}
	return path, nil
}

// mergeGlobalAIConfig copies the global config's model / small_model / provider into
// this round's config — the client does not inherit the global provider automatically
// (measured on a lab run), and without it the model has no source.
//
// provider is inherited as a whole block: if the global config inlines it as a literal
// containing apiKey, the key ends up in the round directory's opencode.json (0600, but
// the round directory has no retention policy); sensitive environments should switch to
// the command's --model. Credentials in auth.json are not in the config and are not copied.
func mergeGlobalAIConfig(cfg *aiClientConfig) error {
	path, ok := globalAIConfigPath()
	if !ok {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取全局客户端配置 %s 失败: %w", path, err)
	}
	var global struct {
		Model      string          `json:"model"`
		SmallModel string          `json:"small_model"`
		Provider   json.RawMessage `json:"provider"`
	}
	if err := json.Unmarshal(data, &global); err != nil {
		return fmt.Errorf("解析全局客户端配置 %s 失败: %w", path, err)
	}
	cfg.Model = global.Model
	cfg.SmallModel = global.SmallModel
	if len(global.Provider) > 0 {
		cfg.Provider = global.Provider
	}
	return nil
}

// globalAIConfigPath returns the global client config path; ok=false when absent (not an error).
func globalAIConfigPath() (string, bool) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", false
	}
	path := filepath.Join(base, filepath.FromSlash(aiGlobalConfigRel))
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	return path, true
}
