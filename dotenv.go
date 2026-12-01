package main

import (
	"errors"
	"log"
	"os"
	"runtime"
	"strings"
)

// dotenvPath 是启动时额外读取的配置文件，位于当前工作目录。程序本身不
// 自动加载它：shell 与 nohup 都不会解析 .env，因此在这里显式读取。
const dotenvPath = ".env"

// loadDotEnv 读取 path 中的 KEY=VALUE 配置并写入进程环境，返回本次真正
// 新增的变量名。已存在的环境变量优先（真实环境变量不会被文件覆盖），
// 文件不存在视为未配置，格式错误的行跳过且不影响其余行。
//
// 返回值只包含变量名，日志中绝不出现变量值，避免管理员密钥进入日志。
func loadDotEnv(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	// 文件里存放的通常是管理员密钥；同机其他用户可读时给出提示（Windows
	// 的权限位不反映 ACL，跳过以免误报）。
	if runtime.GOOS != "windows" {
		if fi, statErr := os.Stat(path); statErr == nil && fi.Mode().Perm()&0o077 != 0 {
			log.Printf("提示：%s 权限为 %o，同机其他用户可能读到其中的密钥，建议改为 600。", path, fi.Mode().Perm())
		}
	}

	var loaded []string
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			line = strings.TrimSpace(rest)
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !validEnvKey(key) {
			log.Printf("忽略 %s 第 %d 行：不是 KEY=VALUE 格式。", path, i+1)
			continue
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		if err := os.Setenv(key, parseDotEnvValue(value)); err != nil {
			log.Printf("忽略 %s 第 %d 行：%v", path, i+1, err)
			continue
		}
		loaded = append(loaded, key)
	}
	return loaded, nil
}

// validEnvKey 只接受常规的标识符，避免把 "a=b" 这类行错当成变量名。
func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		switch {
		case r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// parseDotEnvValue 处理引号与行尾注释：单引号内原样保留，双引号内识别
// 常见转义，未加引号时 " #" 之后视为注释。
func parseDotEnvValue(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) >= 2 {
		switch {
		case value[0] == '\'' && value[len(value)-1] == '\'':
			return value[1 : len(value)-1]
		case value[0] == '"' && value[len(value)-1] == '"':
			return unescapeDotEnv(value[1 : len(value)-1])
		}
	}
	if i := strings.Index(value, " #"); i >= 0 {
		value = value[:i]
	}
	return strings.TrimSpace(value)
}

func unescapeDotEnv(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		default:
			// \" \\ \$ 等按字面字符保留，去掉反斜杠。
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
