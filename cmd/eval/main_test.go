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
