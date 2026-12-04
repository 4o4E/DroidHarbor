package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/joho/godotenv"
)

type clientConfig struct {
	server, token string
}

func readClientConfig() (clientConfig, *commandFailure) {
	var config clientConfig
	home, err := os.UserHomeDir()
	if err != nil {
		return config, &commandFailure{Code: "CONFIG_FILE_ERROR", Message: "无法确定用户主目录：" + err.Error(), exitCode: 2}
	}
	path := filepath.Join(home, ".config", "droidharbor", "config")
	file, err := os.Open(path)
	if err != nil {
		return config, &commandFailure{Code: "CONFIG_FILE_ERROR", Message: err.Error(), exitCode: 2}
	}
	info, err := file.Stat()
	if err != nil {
		return config, &commandFailure{Code: "CONFIG_FILE_ERROR", Message: errors.Join(err, file.Close()).Error(), exitCode: 2}
	}
	if !info.Mode().IsRegular() {
		return config, &commandFailure{Code: "CONFIG_FILE_ERROR", Message: errors.Join(errors.New("客户端配置必须是普通文件："+path), file.Close()).Error(), exitCode: 2}
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return config, &commandFailure{Code: "CONFIG_FILE_PERMISSIONS", Message: errors.Join(errors.New("客户端配置权限过宽，请设置为 0600："+path), file.Close()).Error(), exitCode: 2}
	}
	const sizeLimit = 16 << 10
	data, readErr := io.ReadAll(io.LimitReader(file, sizeLimit+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(data) > sizeLimit {
		return config, &commandFailure{Code: "CONFIG_FILE_ERROR", Message: errors.Join(errors.New("无法完整读取客户端配置（上限 16 KiB）："+path), readErr, closeErr).Error(), exitCode: 2}
	}
	values, err := godotenv.UnmarshalBytes(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))
	// Parser errors can include the original line, which may contain the token.
	if err != nil {
		return config, &commandFailure{Code: "INVALID_CONFIG_FILE", Message: "客户端配置必须使用 key=value 格式：" + path, exitCode: 2}
	}
	server, token := values["server"], values["token"]
	if server == "" || token == "" || strings.ContainsAny(token, " \t\r\n") {
		return config, &commandFailure{Code: "INVALID_CONFIG_FILE", Message: "客户端配置需要非空的 server 和不含空白的 token：" + path, exitCode: 2}
	}
	return clientConfig{server: server, token: token}, nil
}
