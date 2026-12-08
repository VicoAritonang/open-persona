package openpersona

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDateTool(t *testing.T) {
	tool, err := NewDateTool(DateToolOptions{Holidays: []string{"2026-08-17"},
		Today: func() time.Time { return time.Date(2026, 8, 10, 15, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, c := range []struct{ args, want string }{
		// 14 business days from Monday 10 August 2026, across Independence Day.
		{`{"op":"add","date":"2026-08-10","amount":14,"unit":"business_days"}`, "= 2026-08-31 (Monday)"},
		{`{"op":"add","amount":14,"unit":"business_days"}`, "= 2026-08-31 (Monday)"},
		{`{"op":"add","date":"2026-08-31","amount":-14,"unit":"business_days"}`, "= 2026-08-10 (Monday)"},
		{`{"op":"add","date":"2026-01-31","amount":1,"unit":"months"}`, "= 2026-02-28 (Saturday, weekend)"},
		{`{"op":"add","date":"2024-02-29","amount":1,"unit":"years"}`, "= 2025-02-28"},
		{`{"op":"add","date":"2026-08-10","amount":30}`, "= 2026-09-09"},
		{`{"op":"between","date":"2026-08-10","to":"2026-08-31"}`, "21 calendar days, 14 business days"},
		{`{"op":"info","date":"2026-08-17"}`, "2026-08-17 (Monday, holiday) is not a working day"},
	} {
		got, err := tool.Call(ctx, json.RawMessage(c.args))
		if err != nil {
			t.Errorf("%s: %v", c.args, err)
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s:\n got %s\nwant %s", c.args, got, c.want)
		}
	}
	if got, _ := tool.Call(ctx, json.RawMessage(`{"op":"add","date":"2026-08-10","amount":14,"unit":"business_days"}`)); !strings.Contains(got, "2026-08-17 (Monday, holiday)") {
		t.Errorf("skipped days not reported: %s", got)
	}
	if _, err := tool.Call(ctx, json.RawMessage(`{"op":"add","date":"10/08/2026","amount":1}`)); err == nil {
		t.Error("bad date accepted")
	}
	if _, err := NewDateTool(DateToolOptions{Holidays: []string{"17 Agustus"}}); err == nil {
		t.Error("bad holiday accepted")
	}
	if def := tool.OpenAI(); def["type"] != "function" {
		t.Errorf("definition: %v", def)
	}
}
