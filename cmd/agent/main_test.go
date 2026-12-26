package main

import (
	"reflect"
	"testing"

	"github.com/cloudwego/eino/schema"

	"einoagent/session"
)

func TestParseArgs(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want cliOptions
	}{
		{
			name: "默认单 Agent 无会话",
			in:   []string{"你好"},
			want: cliOptions{mode: "single", args: []string{"你好"}},
		},
		{
			name: "交互模式",
			in:   nil,
			want: cliOptions{mode: "single"},
		},
		{
			name: "deep 与 session",
			in:   []string{"--deep", "--session", "demo", "算一下", "2+2"},
			want: cliOptions{mode: "deep", sessionID: "demo", sessionSet: true, args: []string{"算一下", "2+2"}},
		},
		{
			name: "session= 写法与 no-session",
			in:   []string{"--session=面试-01", "--no-session", "问题"},
			want: cliOptions{mode: "single", sessionID: "面试-01", sessionSet: true, noSession: true, args: []string{"问题"}},
		},
		{
			name: "mode deep 空格写法",
			in:   []string{"--mode", "deep", "--help"},
			want: cliOptions{mode: "deep", showHelp: true},
		},
		{
			name: "mode core 覆盖",
			in:   []string{"--deep", "--mode=core", "hi"},
			want: cliOptions{mode: "single", args: []string{"hi"}},
		},
		{
			name: "resume 取最近",
			in:   []string{"--resume"},
			want: cliOptions{mode: "single", resume: true},
		},
		{
			name: "resume 指定 ID 与 deep",
			in:   []string{"--resume", "ask-20261226-101010.000", "--deep"},
			want: cliOptions{mode: "deep", resume: true, resumeID: "ask-20261226-101010.000"},
		},
		{
			name: "resume= 写法与 no-session",
			in:   []string{"--resume=ask-1", "--no-session"},
			want: cliOptions{mode: "single", resume: true, resumeID: "ask-1", noSession: true},
		},
		{
			name: "resume 后跟选项不吞为 ID",
			in:   []string{"--resume", "--no-session"},
			want: cliOptions{mode: "single", resume: true, noSession: true},
		},
		{
			name: "resume 后的多余单词留给 main 报错",
			in:   []string{"--resume", "ask-1", "你好"},
			want: cliOptions{mode: "single", resume: true, resumeID: "ask-1", args: []string{"你好"}},
		},
		{
			name: "budget 空格写法不影响问题",
			in:   []string{"--budget", "8000", "你好"},
			want: cliOptions{mode: "single", budgetRaw: "8000", budgetSet: true, args: []string{"你好"}},
		},
		{
			name: "budget= 写法与 resume",
			in:   []string{"--resume", "--budget=0"},
			want: cliOptions{mode: "single", resume: true, budgetRaw: "0", budgetSet: true},
		},
		{
			name: "budget 缺值留空由 main 报错",
			in:   []string{"--budget"},
			want: cliOptions{mode: "single", budgetSet: true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseArgs(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseArgs(%v)\n got = %+v\nwant = %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseBudget(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{"0", 0, false},
		{"50000", 50000, false},
		{" 8000 ", 8000, false},
		{"", 0, true},
		{"-1", 0, true},
		{"abc", 0, true},
		{"1.5", 0, true},
	} {
		got, err := parseBudget(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseBudget(%q) 应报错, 实际得到 %d", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseBudget(%q) 失败: %v", tc.raw, err)
		} else if got != tc.want {
			t.Errorf("parseBudget(%q) = %d, 期望 %d", tc.raw, got, tc.want)
		}
	}
}

func TestBuildMessages(t *testing.T) {
	history := []session.Message{
		{Role: session.RoleUser, Content: "第一问"},
		{Role: session.RoleAssistant, Content: "第一答"},
	}
	msgs := buildMessages(history, "第二问")
	if len(msgs) != 3 {
		t.Fatalf("应拼出 3 条消息, 实际 %d", len(msgs))
	}
	want := []struct {
		role schema.RoleType
		text string
	}{
		{schema.User, "第一问"},
		{schema.Assistant, "第一答"},
		{schema.User, "第二问"},
	}
	for i, w := range want {
		if msgs[i].Role != w.role || msgs[i].Content != w.text {
			t.Errorf("第 %d 条应为 %s:%s, 实际 %s:%s", i, w.role, w.text, msgs[i].Role, msgs[i].Content)
		}
	}
	// 空历史只发本轮问题
	if got := buildMessages(nil, "首问"); len(got) != 1 || got[0].Role != schema.User || got[0].Content != "首问" {
		t.Errorf("空历史应只发本轮问题: %+v", got)
	}
}
