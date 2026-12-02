package errcode

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLocalizeValidationMsg(t *testing.T) {
	cases := map[string]string{
		"invalid PlaceMultOrderRequest.MultCouponId: value must be greater than or equal to 1":                        "参数 mult_coupon_id 必须大于等于 1",
		"invalid GetDealerMultCouponListRequest.Page: value must be greater than or equal to 1 | caused by: internal": "参数 page 必须大于等于 1",
		"some other error":              "some other error",
		"invalid X.F: unknown rule xyz": "invalid X.F: unknown rule xyz",
	}
	for in, want := range cases {
		if got := LocalizeValidationMsg(in); got != want {
			t.Errorf("got %q want %q", got, want)
		}
	}
}

type fakeValidationError struct{ field, reason string }

func (e fakeValidationError) Error() string  { return "invalid X." + e.field + ": " + e.reason }
func (e fakeValidationError) Field() string  { return e.field }
func (e fakeValidationError) Reason() string { return e.reason }

func TestLocalizeValidationError(t *testing.T) {
	got := LocalizeValidationError(fakeValidationError{"MultCouponId", "value must be greater than or equal to 1"})
	if got != "参数 mult_coupon_id 必须大于等于 1" {
		t.Errorf("got %q", got)
	}
	if got := LocalizeValidationError(errors.New("other")); got != "" {
		t.Errorf("非pgv错误应返回空, got %q", got)
	}
}

func TestToSnakeCase(t *testing.T) {
	for in, want := range map[string]string{
		"MultCouponId": "mult_coupon_id", "OutOrderSn": "out_order_sn",
		"ID": "id", "HTTPServer": "http_server",
	} {
		if got := toSnakeCase(in); got != want {
			t.Errorf("toSnakeCase(%q)=%q want %q", in, got, want)
		}
	}
}

func TestParamErrorDetail(t *testing.T) {
	var req struct {
		MultCouponID uint64 `json:"mult_coupon_id"`
	}
	err := json.Unmarshal([]byte(`{"mult_coupon_id":"346"}`), &req)
	got := paramErrorDetail(err)
	if !strings.Contains(got, "mult_coupon_id") || !strings.Contains(got, "uint64") {
		t.Errorf("参数错误应含字段+类型, got %q", got)
	}
}

// 端到端：fuliApiGo 真实配置响应中文
func TestValidationChineseE2E(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resp := NewResponser(false, true, nil, nil) // isFromRPC=true, isMessage=false
	grpcErr := status.Error(codes.Unknown,
		"code = 404309, msg = invalid PlaceMultOrderRequest.MultCouponId: value must be greater than or equal to 1")
	r := gin.New()
	r.GET("/test", func(c *gin.Context) { resp.Error(c, grpcErr) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/test", nil))
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Code != 404309 || out.Msg != "参数 mult_coupon_id 必须大于等于 1" {
		t.Errorf("响应错误: code=%d msg=%q body=%s", out.Code, out.Msg, w.Body.String())
	}
}
