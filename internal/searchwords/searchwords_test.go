package searchwords

import (
	"slices"
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	for query, want := range map[string][]string{
		"发票":                     {"发票"},
		"  张三  发票\t":             {"张三", "发票"},
		"张三　发票":                  {"张三", "发票"},
		`"quarterly report" ann`: {"quarterly report", "ann"},
		"“季度 报告” 张三":             {"季度 报告", "张三"},
		`6" pipe`:                {`6"`, "pipe"},
		`"open quote`:            {`"open`, "quote"},
		`""`:                     {`""`},
		"foo AND bar":            {"foo", "AND", "bar"},
		"":                       nil,
		"   ":                    nil,
		"a b c d e f g h i j":    {"a", "b", "c", "d", "e", "f", "g", "h i j"},
	} {
		if got := Split(query); !slices.Equal(got, want) {
			t.Errorf("Split(%q) = %q, want %q", query, got, want)
		}
	}
	if got := Split(strings.Repeat(`" `, 1<<20)); len(got) == 0 || len(got) > maxWords {
		t.Errorf("%d words of nothing but quotes", len(got))
	}
}
