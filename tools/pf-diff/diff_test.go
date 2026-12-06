package main

import (
	"encoding/json"
	"testing"
)

func TestCompareStrictTypes(t *testing.T) {
	var a, b any
	_ = json.Unmarshal([]byte(`{"id":"101","items":[],"price":12.50,"timestamp":"old"}`), &a)
	_ = json.Unmarshal([]byte(`{"id":"101","items":[],"price":12.5,"timestamp":"new"}`), &b)
	if diffs := Compare("$", a, b, map[string]bool{"timestamp": true}, 1e-9); len(diffs) != 0 {
		t.Fatalf("expected 0 diffs, got %+v", diffs)
	}

	var c any
	_ = json.Unmarshal([]byte(`{"id":101,"items":null,"price":12.5}`), &c)
	diffs := Compare("$", a, c, map[string]bool{"timestamp": true}, 1e-9)
	if len(diffs) != 2 {
		t.Fatalf("expected 2 type mismatches (id string vs number, items [] vs null), got %+v", diffs)
	}
}

func TestRemapPath(t *testing.T) {
	if got := remapPath("/api/orders?page=1", "/api", "/api/orderbook"); got != "/api/orderbook/orders?page=1" {
		t.Fatalf("unexpected remap: %s", got)
	}
}
