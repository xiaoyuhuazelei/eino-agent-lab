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
		{
			name: "--parallel 空格取值",
			args: []string{"--parallel", "4", "--only=calc-single"},
			want: evalOptions{mode: "single", only: "calc-single", parallelSet: true, parallelRaw: "4"},
		},
		{
			name: "--parallel= 与 html 混用",
			args: []string{"--parallel=8", "--html=out/r.html"},
			want: evalOptions{mode: "single", htmlOut: true, htmlPath: "out/r.html", parallelSet: true, parallelRaw: "8"},
		},
		{
			name: "--parallel 后跟 flag 时不吞掉 flag",
			args: []string{"--parallel", "--json"},
			want: evalOptions{mode: "single", jsonOut: true, parallelSet: true},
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

func TestParseParallel(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{raw: "1", want: 1},
		{raw: "4", want: 4},
		{raw: " 8 ", want: 8},
		{raw: "16", want: 16},
	} {
		got, err := parseParallel(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("parseParallel(%q) = (%d, %v), 期望 (%d, nil)", tc.raw, got, err, tc.want)
		}
	}
	for _, raw := range []string{"", "0", "-1", "17", "abc", "1.5"} {
		if got, err := parseParallel(raw); err == nil {
			t.Errorf("parseParallel(%q) 应报错, 实际返回 %d", raw, got)
		}
	}
}
