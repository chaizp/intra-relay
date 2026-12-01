package main

import (
	"os"
	"path/filepath"
	"testing"
)

// writeEnvFile 在临时目录写一个 .env，返回其路径。
func writeEnvFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDotEnvParsesAndPreservesExisting(t *testing.T) {
	const existing = "DOTENV_TEST_EXISTING"
	const plain = "DOTENV_TEST_PLAIN"
	const quoted = "DOTENV_TEST_QUOTED"
	const single = "DOTENV_TEST_SINGLE"
	const exported = "DOTENV_TEST_EXPORT"
	const commented = "DOTENV_TEST_COMMENT"
	const badLine = "DOTENV_TEST_BAD"
	const empty = "DOTENV_TEST_EMPTY"
	for _, key := range []string{existing, plain, quoted, single, exported, commented, empty} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	t.Setenv(existing, "from-env")

	path := writeEnvFile(t, "\ufeff# 注释行\r\n"+
		existing+"=from-file\r\n"+
		plain+" = value with spaces \r\n"+
		quoted+`="dQ\"x\nnext"`+"\r\n"+
		single+`='raw \n kept'`+"\r\n"+
		"export "+exported+"=exported-value\r\n"+
		commented+"=keep # trailing comment\r\n"+
		"not a kv line\r\n"+
		"1BADKEY=x\r\n"+
		empty+"=\r\n")

	loaded, err := loadDotEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) == 0 {
		t.Fatal("应至少载入一个变量")
	}
	for _, key := range loaded {
		if key == existing {
			t.Fatal("已存在的环境变量不应被 .env 覆盖")
		}
	}
	if got := os.Getenv(existing); got != "from-env" {
		t.Fatalf("已存在变量被覆盖为 %q", got)
	}
	if got := os.Getenv(plain); got != "value with spaces" {
		t.Fatalf("未加引号的值解析错误: %q", got)
	}
	if got := os.Getenv(quoted); got != "dQ\"x\nnext" {
		t.Fatalf("双引号转义解析错误: %q", got)
	}
	if got := os.Getenv(single); got != `raw \n kept` {
		t.Fatalf("单引号内容应原样保留: %q", got)
	}
	if got := os.Getenv(exported); got != "exported-value" {
		t.Fatalf("export 前缀未处理: %q", got)
	}
	if got := os.Getenv(commented); got != "keep" {
		t.Fatalf("行尾注释未去除: %q", got)
	}
	if _, ok := os.LookupEnv(badLine); ok {
		t.Fatal("非法行不应写入环境变量")
	}
	if value, ok := os.LookupEnv(empty); !ok || value != "" {
		t.Fatalf("空值应被设置为空字符串: %q ok=%v", value, ok)
	}
	t.Cleanup(func() {
		for _, key := range []string{plain, quoted, single, exported, commented, empty} {
			os.Unsetenv(key)
		}
	})
}

func TestLoadDotEnvMissingFileIsNotAnError(t *testing.T) {
	loaded, err := loadDotEnv(filepath.Join(t.TempDir(), "absent.env"))
	if err != nil {
		t.Fatalf("文件不存在不应报错: %v", err)
	}
	if len(loaded) != 0 {
		t.Fatalf("不应载入任何变量: %v", loaded)
	}
}

// TestLoadDotEnvFeedsAdminToken 验证真实场景：密钥只在 .env 里时，启动前
// 的解析能让 os.Getenv 读到它。
func TestLoadDotEnvFeedsAdminToken(t *testing.T) {
	os.Unsetenv("GATEWAY_ADMIN_TOKEN")
	t.Cleanup(func() { os.Unsetenv("GATEWAY_ADMIN_TOKEN") })
	path := writeEnvFile(t, "GATEWAY_ADMIN_TOKEN=dotenv-admin-token-value\n")
	if _, err := loadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("GATEWAY_ADMIN_TOKEN"); got != "dotenv-admin-token-value" {
		t.Fatalf("GATEWAY_ADMIN_TOKEN = %q", got)
	}
}

func TestParseDotEnvValue(t *testing.T) {
	cases := map[string]string{
		"plain":             "plain",
		`  spaced  `:        "spaced",
		`"quoted value"`:    "quoted value",
		`'single value'`:    "single value",
		`value # comment`:   "value",
		`value#not-comment`: "value#not-comment",
		`""`:                "",
		`"a\tb"`:            "a\tb",
		`"a\\b"`:            `a\b`,
		`"unterminated`:     `"unterminated`,
	}
	for in, want := range cases {
		if got := parseDotEnvValue(in); got != want {
			t.Fatalf("parseDotEnvValue(%q) = %q, want %q", in, got, want)
		}
	}
}
