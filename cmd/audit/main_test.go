package main

import (
	"strings"
	"testing"

	"einoagent/audit"
)

func TestParseArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want options
	}{
		{
			name: "无参数走默认",
			args: nil,
			want: options{},
		},
		{
			name: "完整选项",
			args: []string{"--path", "agent", "--out", "notes/a.md", "--budget", "5000", "--fail-on", "P1", "--no-static", "--print"},
			want: options{path: "agent", out: "notes/a.md", budgetSet: true, budgetRaw: "5000", failOn: "P1", noStatic: true, printOut: true},
		},
		{
			name: "等号写法",
			args: []string{"--path=agent", "--out=out/a.md", "--budget=0", "--fail-on=p2"},
			want: options{path: "agent", out: "out/a.md", budgetSet: true, budgetRaw: "0", failOn: "p2"},
		},
		{
			name: "budget 缺值留空由 main 报错",
			args: []string{"--budget"},
			want: options{budgetSet: true},
		},
		{
			name: "budget 后跟 flag 不吞掉后面的 flag",
			args: []string{"--budget", "--print"},
			want: options{budgetSet: true, printOut: true},
		},
		{
			name: "help",
			args: []string{"--help"},
			want: options{showHelp: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseArgs(tc.args)
			if err != nil {
				t.Fatalf("parseArgs(%v) 不应报错: %v", tc.args, err)
			}
			if got != tc.want {
				t.Errorf("parseArgs(%v) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}

	badCases := [][]string{
		{"foo"},
		{"--unknown"},
		{"--path"},
		{"--path", "--out", "a.md"},
		{"--path="},
		{"--out"},
		{"--out", "--print"},
		{"--out="},
		{"--fail-on"},
	}
	for _, args := range badCases {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("parseArgs(%v) 应报错", args)
		}
	}
}

func TestParseBudget(t *testing.T) {
	for _, ok := range []string{"0", "5000", " 8000 "} {
		if n, err := parseBudget(ok); err != nil || n != 8000 && n != 0 && n != 5000 {
			t.Errorf("parseBudget(%q) = %d, %v", ok, n, err)
		}
	}
	for _, bad := range []string{"", "-1", "abc", "1.5"} {
		if _, err := parseBudget(bad); err == nil || !strings.Contains(err.Error(), "--budget") {
			t.Errorf("parseBudget(%q) 应报错, 实际 %v", bad, err)
		}
	}
}

func TestParseFailOn(t *testing.T) {
	cases := map[string]string{"": "", "none": "", "NONE": "", "p0": "p0", "P1": "p1", " p2 ": "p2"}
	for raw, want := range cases {
		got, err := parseFailOn(raw)
		if err != nil || got != want {
			t.Errorf("parseFailOn(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	if _, err := parseFailOn("high"); err == nil {
		t.Error("非法级别应报错")
	}
}

func TestFailOnTriggered(t *testing.T) {
	findings := []audit.Finding{
		{ID: "A-01", Severity: audit.SevP1},
		{ID: "A-02", Severity: audit.SevP2},
	}
	cases := []struct {
		failOn string
		want   bool
	}{
		{"p0", false},
		{"p1", true},
		{"p2", true},
		{"none", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := failOnTriggered(findings, tc.failOn); got != tc.want {
			t.Errorf("failOnTriggered(%q) = %v, want %v", tc.failOn, got, tc.want)
		}
	}
	if failOnTriggered(nil, "p2") {
		t.Error("没有问题时应返回 false")
	}
	p0Only := []audit.Finding{{ID: "A-01", Severity: audit.SevP0}}
	if !failOnTriggered(p0Only, "p1") {
		t.Error("P0 应触发 --fail-on p1")
	}
}

func TestVetSummaryAndOneLine(t *testing.T) {
	if got := vetSummary("  \n"); got != "go vet 无输出" {
		t.Errorf("空输出文案不对: %q", got)
	}
	if got := vetSummary("a\nb\n"); !strings.Contains(got, "2 行") {
		t.Errorf("应统计 2 行: %q", got)
	}
	if got := oneLine("  a\r\nb\t c  "); got != "a b\t c" {
		t.Errorf("oneLine 结果不对: %q", got)
	}
}
