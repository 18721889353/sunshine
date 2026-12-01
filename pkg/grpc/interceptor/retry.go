package interceptor

import (
	"time"

	grpc_retry "github.com/grpc-ecosystem/go-grpc-middleware/retry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

// ---------------------------------- client interceptor ----------------------------------

var (
	// default error codes for triggering a retry.
	// 必须包含 Internal/DeadlineExceeded/Unavailable——WithRetryErrCodes 的 switch
	// 把这三码视为"已在默认集合"而跳过追加；若默认集合只有 Internal，
	// 调用方显式传 DeadlineExceeded/Unavailable 将永远不生效（静默丢码）。
	defaultErrCodes = []codes.Code{codes.Internal, codes.DeadlineExceeded, codes.Unavailable}
)

// RetryOption set the retry retryOptions.
type RetryOption func(*retryOptions)

type retryOptions struct {
	times    uint
	interval time.Duration
	errCodes []codes.Code
}

func defaultRetryOptions() *retryOptions {
	return &retryOptions{
		times:    2,                      // default retry times
		interval: time.Millisecond * 100, // default retry interval 100 ms
		errCodes: defaultErrCodes,        // default error code for triggering a retry
	}
}

func (o *retryOptions) apply(opts ...RetryOption) {
	for _, opt := range opts {
		opt(o)
	}
}

// WithRetryTimes set number of retries, max 10
func WithRetryTimes(n uint) RetryOption {
	return func(o *retryOptions) {
		if n > 10 {
			n = 10
		}
		o.times = n
	}
}

// WithRetryInterval set the retry interval from 1 ms to 10 seconds
func WithRetryInterval(t time.Duration) RetryOption {
	return func(o *retryOptions) {
		if t < time.Millisecond {
			t = time.Millisecond
		} else if t > 10*time.Second {
			t = 10 * time.Second
		}
		o.interval = t
	}
}

// WithRetryErrCodes set the trigger retry error code.
// 注意：必须基于 defaultErrCodes 构造【局部副本】——直接 append 到包级切片
// 会污染后续所有 retry 实例（且并发创建拦截器时有 data race）。
func WithRetryErrCodes(errCodes ...codes.Code) RetryOption {
	retryCodes := append([]codes.Code(nil), defaultErrCodes...) // 局部副本
	for _, errCode := range errCodes {
		switch errCode {
		case codes.Internal, codes.DeadlineExceeded, codes.Unavailable:
			// 已在默认集合中
		default:
			retryCodes = append(retryCodes, errCode)
		}
	}
	return func(o *retryOptions) {
		o.errCodes = retryCodes
	}
}

// UnaryClientRetry client-side retry unary interceptor
func UnaryClientRetry(opts ...RetryOption) grpc.UnaryClientInterceptor {
	o := defaultRetryOptions()
	o.apply(opts...)

	return grpc_retry.UnaryClientInterceptor(
		grpc_retry.WithMax(o.times), // set the number of retries
		grpc_retry.WithBackoff(func(_ uint) time.Duration { // set retry interval
			// 重试次数突增 = 下游劣化的早期信号（最终成功也会记，这正是价值）
			pkgmetrics.ObserveRetry("grpc-unary-client")
			return o.interval
		}),
		grpc_retry.WithCodes(o.errCodes...), // set retry error code
	)
}

// StreamClientRetry client-side retry stream interceptor
func StreamClientRetry(opts ...RetryOption) grpc.StreamClientInterceptor {
	o := defaultRetryOptions()
	o.apply(opts...)

	return grpc_retry.StreamClientInterceptor(
		grpc_retry.WithMax(o.times), // set the number of retries
		grpc_retry.WithBackoff(func(_ uint) time.Duration { // set retry interval
			pkgmetrics.ObserveRetry("grpc-stream-client")
			return o.interval
		}),
		grpc_retry.WithCodes(o.errCodes...), // set retry error code
	)
}
