package interceptor

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

// ---------------------------------- client interceptor ----------------------------------

var timeoutVal = time.Second * 10

// UnaryClientTimeout client-side timeout unary interceptor
func UnaryClientTimeout(d time.Duration) grpc.UnaryClientInterceptor {
	if d < time.Millisecond {
		d = timeoutVal
	}

	return func(ctx context.Context, method string, req, resp interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		err := invoker(ctx, method, req, resp, cc, opts...)
		// 超时是系统劣化的早期信号——必须可见（server 可能返回 DeadlineExceeded，
		// 也可能 ctx 先到期，两种都覆盖）
		if status.Code(err) == codes.DeadlineExceeded || ctx.Err() == context.DeadlineExceeded {
			pkgmetrics.ObserveTimeout("grpc-unary-client")
		}
		return err
	}
}

// timeoutClientStream 包装 ClientStream：把 WithTimeout 的 cancel 绑定到流的生命周期，
// 而不是建流后立即 defer cancel（那会让后续 Send/Recv 全部 Canceled，流式调用直接不可用）。
type timeoutClientStream struct {
	grpc.ClientStream
	cancel context.CancelFunc
}

// RecvMsg 在流结束（EOF 或错误）时释放 timeout 资源。
// 若调用方不 Recv（如单向发送），timer 到期会自动 cancel，不会永久泄漏。
func (s *timeoutClientStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err != nil {
		// 流建立后的超时同样要记指标——否则流式超时指标恒 0（曾漏）。
		if status.Code(err) == codes.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
			pkgmetrics.ObserveTimeout("grpc-stream-client")
		}
		s.cancel()
	}
	return err
}

// StreamClientTimeout 流式客户端超时拦截器。
// 超时 ctx 在流结束（RecvMsg 返回 EOF/错误）或建流失败时释放，
// 不在建流后立即 cancel（那会让后续 Send/Recv 全部 Canceled）。
func StreamClientTimeout(d time.Duration) grpc.StreamClientInterceptor {
	if d < time.Millisecond {
		d = timeoutVal
	}

	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		ctx, cancel := context.WithTimeout(ctx, d)
		stream, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			cancel() // 建流失败：立即释放，无流可绑定
			if status.Code(err) == codes.DeadlineExceeded || ctx.Err() == context.DeadlineExceeded {
				pkgmetrics.ObserveTimeout("grpc-stream-client")
			}
			return nil, err
		}
		// 建流成功：cancel 交给包装 stream，在流结束时调用。
		return &timeoutClientStream{ClientStream: stream, cancel: cancel}, nil
	}
}
