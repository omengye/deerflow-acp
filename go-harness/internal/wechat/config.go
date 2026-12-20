package wechat

// Config preserves the public WeChat configuration used for legacy channel migration.
type Config struct {
	Enabled      bool     `yaml:"enabled" json:"enabled"`
	Workspace    string   `yaml:"workspace" json:"workspace"`
	AllowedUsers []string `yaml:"allowed_users" json:"allowed_users"`
	Approval     string   `yaml:"approval" json:"approval"`
}
