package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/compose"
)

func TestReadGuardLimitsReadFile(t *testing.T) {
	calls := 0
	body := strings.Repeat("x", 30*1024)
	next := func(_ context.Context, _ *compose.ToolInput) (*compose.ToolOutput, error) {
		calls++
		return &compose.ToolOutput{Result: body}, nil
	}
	guarded := readGuard().Invokable(next)
	ctx := context.Background()
	call := func(name string) *compose.ToolOutput {
		out, err := guarded(ctx, &compose.ToolInput{Name: name, Arguments: `{"path":"a.go"}`})
		if err != nil {
			t.Fatalf("中间件不应返回错误: %v", err)
		}
		return out
	}

	// 前 3 次各 30KB(累计 90KB)放行; 第 4~6 次会超过 96KB, 替换成跳过提示
	for i := 0; i < 3; i++ {
		if out := call("read_file"); out.Result != body {
			t.Fatalf("第 %d 次应放行完整内容, 实际 %q", i+1, out.Result)
		}
	}
	for i := 0; i < 3; i++ {
		if out := call("read_file"); !strings.Contains(out.Result, "字节上限") {
			t.Fatalf("第 %d 次应因字节上限被跳过: %q", i+4, out.Result)
		}
	}
	if calls != 6 {
		t.Fatalf("前 6 次应实际调用底层读取, 实际 %d", calls)
	}
	// 第 7 次触发次数上限, 不再调用底层
	if out := call("read_file"); !strings.Contains(out.Result, "阅读上限") {
		t.Fatalf("第 7 次应被次数上限拦截: %q", out.Result)
	}
	if calls != 6 {
		t.Fatalf("超过次数上限后不应再调用底层, 实际 %d", calls)
	}
	// 非 read_file 工具不受限制
	if out := call("search_code"); out.Result != body || calls != 7 {
		t.Fatalf("非 read_file 工具应原样透传: calls=%d result=%q", calls, out.Result)
	}
}
