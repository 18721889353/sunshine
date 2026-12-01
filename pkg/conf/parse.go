// Package conf 是解析 YAML、JSON、TOML 配置文件到 Go 结构体的包。
package conf

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/viper"

	"github.com/go-viper/mapstructure/v2"
)

// Parse 解析配置文件到结构体，支持 YAML、TOML、JSON 等格式，并且如果提供了 reload 函数，则开启监听配置文件变化
func Parse(configFile string, obj interface{}, reloads ...func()) error {
	// 获取配置文件的绝对路径
	confFileAbs, err := filepath.Abs(configFile)
	if err != nil {
		return err
	}

	// 分离文件路径和文件名
	filePathStr, filename := filepath.Split(confFileAbs)
	ext := strings.TrimLeft(path.Ext(filename), ".")     // 获取文件扩展名
	filename = strings.ReplaceAll(filename, "."+ext, "") // 去掉文件后缀名

	// 设置 Viper 的配置路径、文件名和文件类型
	viper.AddConfigPath(filePathStr) // 路径
	viper.SetConfigName(filename)    // 文件名
	viper.SetConfigType(ext)         // 文件类型

	// 读取配置文件
	err = viper.ReadInConfig()
	if err != nil {
		return err
	}

	// 将配置文件内容解析到结构体。
	// 【必须用 yaml tag 匹配】viper 默认用 mapstructure tag / 字段名，
	// 而生成器生成的结构体只有 yaml/json tag：带下划线的 key（如 go_goroutines、
	// db_pool_in_use_connections）字段名是 GoGoroutines/DBPoolInUseConnections，
	// 默认匹配不上 → 静默解析为 0（阈值配置失效却不报错）。
	err = viper.Unmarshal(obj, func(c *mapstructure.DecoderConfig) {
		c.TagName = "yaml"
	})
	if err != nil {
		return err
	}

	// 如果提供了 reload 函数，则开启配置文件监听
	if len(reloads) > 0 {
		watchConfig(obj, reloads...)
	}

	return nil
}

// ParseConfigData 解析数据到结构体
func ParseConfigData(data []byte, format string, obj interface{}) error {
	// 设置 Viper 的配置类型
	viper.SetConfigType(format)

	// 从字节流读取配置
	err := viper.ReadConfig(bytes.NewBuffer(data))
	if err != nil {
		return err
	}

	// 将配置内容解析到结构体（同样用 yaml tag 匹配，见 Parse 注释）
	return viper.Unmarshal(obj, func(c *mapstructure.DecoderConfig) {
		c.TagName = "yaml"
	})
}

// watchConfig 监听配置文件更新
func watchConfig(obj interface{}, reloads ...func()) {
	// 开启 Viper 的配置监听
	viper.WatchConfig()

	// 当配置文件发生变化时调用回调函数
	// 注意：在 Windows 上 OnConfigChange 可能会被调用两次
	viper.OnConfigChange(func(_ fsnotify.Event) {
		// 将配置文件内容解析到结构体
		err := viper.Unmarshal(obj)
		if err != nil {
			fmt.Println("viper.Unmarshal error: ", err)
		} else {
			// 调用所有提供的 reload 函数
			for _, reload := range reloads {
				reload()
			}
		}
	})
}

// webhookKeyPattern 匹配 URL query 里的 key 参数（企微机器人 key 等凭据）。
// 不依赖 JSON 字段名——真实配置的 URL 出现在 webhookRoutes[].urls（字段 "urls"），
// 而非 "webhookURL"，按字段名脱敏会完全漏掉。
var webhookKeyPattern = regexp.MustCompile(`(?i)([?&]key=)[^&\s"']+`)

// Show 打印配置信息（隐藏敏感字段）
func Show(obj interface{}, fields ...string) string {
	var out string

	// 将结构体转换为 JSON 格式的字符串
	data, err := json.MarshalIndent(obj, "", "    ")
	if err != nil {
		fmt.Println("json.MarshalIndent error: ", err)
		return ""
	}

	// 添加默认的敏感字段（提到循环外——原来每行 append 一次导致 fields 重复累积）。
	// 先复制再 append：避免调用方传入带余量的 slice 时被写入（切片别名污染）。
	fields = append(append([]string(nil), fields...),
		`"dsn"`, `"password"`, `"pwd"`, `"webhookURL"`, `"urls"`,
		`"accessKeyId"`, `"accessKeySecret"`, `"signingKey"`, `"signKey"`,
		`"token"`, `"accessToken"`, `"sign"`)

	// 逐行读取 JSON 字符串并隐藏敏感字段
	buf := bufio.NewReader(bytes.NewReader(data))
	for {
		line, err := buf.ReadString('\n')
		if err != nil {
			break
		}
		out += hideSensitiveFields(line, fields...)
	}

	return out
}

// hideSensitiveFields 隐藏敏感字段
func hideSensitiveFields(line string, fields ...string) string {
	// 任何 URL 的 ?key= 参数一律脱敏（不依赖字段名）。
	// 必须放在 DSN 分支之前：否则含 @ 的 URL 会先被 replaceDSN 处理，key 仍泄露。
	line = webhookKeyPattern.ReplaceAllString(line, "${1}******")

	// webhookURL 必须走专用脱敏：其值含 "://" 和 "?key="，若 URL 里含 @
	// （basic auth / 特殊编码）会被下面的 DSN 分支误判为 user:pass@host，
	// replaceDSN 按 DSN 格式切分导致 key 泄露——凭证泄露是红线。
	if idx := strings.Index(line, `"webhookURL"`); idx >= 0 {
		const field = `"webhookURL"`
		return fmt.Sprintf("%s: \"******\",\n", line[:idx+len(field)])
	}
	for _, field := range fields {
		if strings.Contains(line, field) {
			index := strings.Index(line, field)
			// 如果包含用户名和密码，则替换 DSN 中的密码
			if strings.Contains(line, "@") && strings.Contains(line, ":") {
				return replaceDSN(line)
			}
			// 替换敏感字段的值为 "******"
			return fmt.Sprintf("%s: \"******\",\n", line[:index+len(field)])
		}
	}

	// 如果包含用户名和密码，则替换 DSN 中的密码
	if strings.Contains(line, "@") && strings.Contains(line, ":") {
		return replaceDSN(line)
	}

	return line
}

// replaceDSN 替换 DSN 中的密码
func replaceDSN(str string) string {
	data := []byte(str)
	start, end := 0, 0
	for k, v := range data {
		if v == ':' {
			start = k
		}
		if v == '@' {
			end = k
			break
		}
	}

	if start >= end {
		return str
	}

	// 替换密码部分为 "******"
	return fmt.Sprintf("%s******%s", data[:start+1], data[end:])
}
