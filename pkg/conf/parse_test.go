package conf

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

var c = make(map[string]interface{})

func TestShow(t *testing.T) {
	t.Log(Show(c))
	t.Log(Show(make(chan string)))
}

func Test_replaceDSN(t *testing.T) {
	dsn := "default:123456@192.168.3.37:6379/0"
	t.Log(replaceDSN(dsn))

	dsn = "default:123456:192.168.3.37:6379/0"
	t.Log(replaceDSN(dsn))
}

func Test_hideSensitiveFields(t *testing.T) {
	var keywords []string
	keywords = append(keywords, `"dsn"`, `"password"`, `"name"`)
	str := Show(c, keywords...)

	fmt.Printf("%s", hideSensitiveFields(str))

	str = "\ndefault:123456@192.168.3.37:6379/0\n"
	fmt.Printf("%s", hideSensitiveFields(str))
}

// test listening for configuration file updates
func TestParse(t *testing.T) {
	conf := make(map[string]interface{})

	reloads := []func(){
		func() {
			fmt.Println("close and reconnect mysql")
			fmt.Println("close and reconnect redis")
		},
	}

	err := Parse("test.yml", &conf, reloads...)
	if err != nil {
		t.Error(err)
		return
	}

	time.Sleep(time.Second)
	content, _ := os.ReadFile("test.yml")
	contentChange := append(content, byte('#'))
	time.Sleep(time.Millisecond * 100)
	_ = os.WriteFile("test.yml", contentChange, 0666) // change file
	time.Sleep(time.Millisecond * 100)
	_ = os.WriteFile("test.yml", content, 0666) // recovery documents
	time.Sleep(time.Millisecond * 100)
}

func TestParseErr(t *testing.T) {
	// result error test
	err := Parse("test.yml", nil)
	t.Log(err)

	// not found error test
	err = Parse("notfound.yml", &c)
	t.Log(err)
}

func TestParseConfigData(t *testing.T) {
	conf := make(map[string]interface{})

	data, err := os.ReadFile("test.yml")
	if err != nil {
		t.Error(err)
		return
	}
	err = ParseConfigData(data, "yaml", &conf)
	if err != nil {
		t.Error(err)
		return
	}
	t.Log(Show(conf))
}

// TestShow_WebhookURLRedacted 守护：webhookURL 含企微机器人 key，
// /config 端点暴露配置时必须脱敏（新增默认敏感字段，防 key 泄露被劫持）。
// TestShow_WebhookURLWithAtRedacted webhook URL 含 @ 时也必须整值脱敏——
// 不能误走 DSN 替换分支（key 泄露是红线）。
func TestShow_WebhookURLWithAtRedacted(t *testing.T) {
	cfg := struct {
		WebhookURL string `json:"webhookURL"`
	}{
		WebhookURL: "https://user:pass@qyapi.weixin.qq.com/cgi-bin/webhook/send?key=SECRET_KEY_AT",
	}
	out := Show(cfg)
	if strings.Contains(out, "SECRET_KEY_AT") || strings.Contains(out, "user:pass@") {
		t.Errorf("webhookURL 含 @ 时必须整值脱敏, got %q", out)
	}
}

func TestShow_WebhookURLRedacted(t *testing.T) {
	cfg := struct {
		WebhookURL string `json:"webhookURL"`
		Interval   int    `json:"intervalSec"`
	}{
		WebhookURL: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=SECRET_KEY_123",
		Interval:   60,
	}
	out := Show(cfg)
	if strings.Contains(out, "SECRET_KEY_123") {
		t.Errorf("webhookURL 的 key 必须脱敏, got %q", out)
	}
	if !strings.Contains(out, "******") {
		t.Errorf("脱敏后应有 ****** 标记, got %q", out)
	}
	if !strings.Contains(out, "60") {
		t.Errorf("非敏感字段应保留, got %q", out)
	}
}

// TestShow_WebhookRoutesURLsRedacted 真实配置守护：webhook key 在
// webhookRoutes[].urls（JSON key "urls"）而非 "webhookURL"。
// 旧实现按字段名脱敏，真实配置 key 明文泄露——本用例必须用真实字段名。
func TestShow_WebhookRoutesURLsRedacted(t *testing.T) {
	cfg := struct {
		WebhookRoutes []struct {
			Types []string `json:"types"`
			Urls  []string `json:"urls"`
		} `json:"webhookRoutes"`
	}{
		WebhookRoutes: []struct {
			Types []string `json:"types"`
			Urls  []string `json:"urls"`
		}{
			{
				Types: []string{"alert"},
				Urls: []string{
					"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=SECRET_ROUTE_KEY_123",
				},
			},
		},
	}
	out := Show(cfg)
	if strings.Contains(out, "SECRET_ROUTE_KEY_123") {
		t.Errorf("webhookRoutes.urls 的 key 必须脱敏（真实配置字段名）, got %q", out)
	}
	if !strings.Contains(out, "******") {
		t.Errorf("脱敏后应有 ****** 标记, got %q", out)
	}
}

// TestShow_AccessKeysRedacted 其他凭据字段也必须脱敏。
func TestShow_AccessKeysRedacted(t *testing.T) {
	cfg := struct {
		AccessKeyID     string `json:"accessKeyId"`
		AccessKeySecret string `json:"accessKeySecret"`
		Password        string `json:"password"`
	}{
		AccessKeyID:     "SECRET_AK_ID",
		AccessKeySecret: "SECRET_AK_KEY",
		Password:        "SECRET_PWD",
	}
	out := Show(cfg)
	for _, secret := range []string{"SECRET_AK_ID", "SECRET_AK_KEY", "SECRET_PWD"} {
		if strings.Contains(out, secret) {
			t.Errorf("凭据 %s 必须脱敏, got %q", secret, out)
		}
	}
}

// TestParse_YamlTagWithUnderscore 带下划线的 yaml key 必须能解析到生成的结构体字段。
// viper 默认用 mapstructure tag/字段名，生成器只有 yaml tag——
// go_goroutines → GoGoroutines 字段名匹配不上，静默解析为 0（阈值失效无感知）。
func TestParse_YamlTagWithUnderscore(t *testing.T) {
	data := []byte("go_goroutines: 123\ndb_pool_in_use_connections: 45\nmaxIdleConns: 6\n")
	type cfg struct {
		GoGoroutines           int `yaml:"go_goroutines"`
		DBPoolInUseConnections int `yaml:"db_pool_in_use_connections"`
		MaxIdleConns           int `yaml:"maxIdleConns"`
	}
	var c cfg
	if err := ParseConfigData(data, "yaml", &c); err != nil {
		t.Fatal(err)
	}
	if c.GoGoroutines != 123 || c.DBPoolInUseConnections != 45 || c.MaxIdleConns != 6 {
		t.Errorf("下划线 key 解析失败: %+v", c)
	}
}
