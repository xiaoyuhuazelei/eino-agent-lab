package main

import (
	"testing"

	"einoagent/eval"
)

func TestFilterCases(t *testing.T) {
	cases := []eval.Case{{ID: "calc-single"}, {ID: "time-now"}, {ID: "read-config"}}
	got := filterCases(cases, "time-now, read-config")
	if len(got) != 2 || got[0].ID != "time-now" || got[1].ID != "read-config" {
		t.Fatalf("按 ID 筛选结果不对: %+v", got)
	}
	if got := filterCases(cases, "missing"); len(got) != 0 {
		t.Fatalf("不存在的 ID 应返回空: %+v", got)
	}
}

func TestParseArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want evalOptions
	}{
		{
			name: "无参数走默认单选模式",
			args: nil,
			want: evalOptions{mode: "single"},
		},
		{
			name: "deep + json + only",
			args: []string{"--deep", "--json", "--only", "calc-single,time-now"},
			want: evalOptions{mode: "deep", jsonOut: true, only: "calc-single,time-now"},
		},
		{
			name: "--only= 与 --mode=deep",
			args: []string{"--mode=deep", "--only=deep-delegate-calc"},
			want: evalOptions{mode: "deep", only: "deep-delegate-calc"},
		},
		{
			name: "--html 不带路径使用默认路径",
			args: []string{"--html"},
			want: evalOptions{mode: "single", htmlOut: true},
		},
		{
			name: "--html= 指定输出路径",
			args: []string{"--html=out/report.html", "--json"},
			want: evalOptions{mode: "single", jsonOut: true, htmlOut: true, htmlPath: "out/report.html"},
		},
		{
			name: "--html 空格跟路径",
			args: []string{"--only=calc-single", "--html", "out/eval.html"},
			want: evalOptions{mode: "single", only: "calc-single", htmlOut: true, htmlPath: "out/eval.html"},
		},
		{
			name: "--html 后跟 flag 时不吞掉 flag",
			args: []string{"--html", "--only=time-now", "--deep"},
			want: evalOptions{mode: "deep", only: "time-now", htmlOut: true},
		},
		{
			name: "--html= 空值回退默认路径",
			args: []string{"--html="},
			want: evalOptions{mode: "single", htmlOut: true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseArgs(tc.args); got != tc.want {
				t.Fatalf("parseArgs(%v) = %+v, 期望 %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestResolveHTMLPath(t *testing.T) {
	if got := resolveHTMLPath(evalOptions{}); got != "" {
		t.Errorf("未启用 --html 应返回空串, 实际 %q", got)
	}
	if got := resolveHTMLPath(evalOptions{htmlOut: true}); got != defaultHTMLPath {
		t.Errorf("--html 默认路径应为 %q, 实际 %q", defaultHTMLPath, got)
	}
	if got := resolveHTMLPath(evalOptions{htmlOut: true, htmlPath: "out/x.html"}); got != "out/x.html" {
		t.Errorf("显式路径应原样返回, 实际 %q", got)
	}
}
