package interceptor

import (
	"context"
	"io"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

// TestWithRetryErrCodes_NoGlobalPollution 多次调用不能污染全局 defaultErrCodes。
func TestWithRetryErrCodes_NoGlobalPollution(t *testing.T) {
	before := len(defaultErrCodes)
	_ = WithRetryErrCodes(codes.NotFound)
	if len(defaultErrCodes) != before {
		t.Fatalf("WithRetryErrCodes 修改了全局 defaultErrCodes: %d -> %d", before, len(defaultErrCodes))
	}
	opt := WithRetryErrCodes(codes.NotFound)
	o := &retryOptions{}
	opt(o)
	if len(o.errCodes) != before+1 {
		t.Errorf("局部副本应含新增 code, got %d want %d", len(o.errCodes), before+1)
	}
	// 第二次调用不应累积第一次的追加
	o2 := &retryOptions{}
	WithRetryErrCodes(codes.AlreadyExists)(o2)
	if len(o2.errCodes) != before+1 {
		t.Errorf("第二次调用应按默认+1, got %d want %d", len(o2.errCodes), before+1)
	}
}

// TestStreamClientTimeout_ContextAliveAfterBuild 建流成功后 ctx 不能立即被取消
// （否则 Send/Recv 全部 Canceled，流式调用不可用）。
func TestStreamClientTimeout_ContextAliveAfterBuild(t *testing.T) {
	var builtCtx context.Context
	var streamer grpc.Streamer = func(ctx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		builtCtx = ctx
		return &fakeClientStream{ctx: ctx}, nil
	}

	interceptor := StreamClientTimeout(10 * timeoutVal)
	stream, err := interceptor(context.Background(), &grpc.StreamDesc{}, nil, "/test", streamer)
	if err != nil {
		t.Fatalf("建流失败: %v", err)
	}
	if builtCtx == nil {
		t.Fatal("streamer 未收到 ctx")
	}
	if err := builtCtx.Err(); err != nil {
		t.Errorf("建流后 ctx 不应立即取消, got %v（原实现 defer cancel 会在此失败）", err)
	}
	// 模拟流结束（RecvMsg 返回 EOF）后 cancel 生效
	if err := stream.RecvMsg(nil); err != io.EOF {
		t.Errorf("fake stream 应返回 io.EOF, got %v", err)
	}
	if err := builtCtx.Err(); err == nil {
		t.Error("流结束后 ctx 应被取消（释放 timeout 资源）")
	}
}

// fakeClientStream 最小化实现 grpc.ClientStream。
type fakeClientStream struct {
	ctx context.Context
}

func (f *fakeClientStream) Header() (metadata.MD, error) { return nil, nil }
func (f *fakeClientStream) Trailer() metadata.MD         { return nil }
func (f *fakeClientStream) CloseSend() error             { return nil }
func (f *fakeClientStream) Context() context.Context     { return f.ctx }
func (f *fakeClientStream) SendMsg(any) error            { return nil }
func (f *fakeClientStream) RecvMsg(any) error            { return io.EOF }
