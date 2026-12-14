package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestJSONSemanticEquality_SuppressesReorderedKeys(t *testing.T) {
	prior := types.StringValue(`{"a":1,"b":2}`)
	planned := types.StringValue(`{"b":2,"a":1}`)

	resp := &planmodifier.StringResponse{PlanValue: planned}
	jsonSemanticEqualityModifier{}.PlanModifyString(context.Background(), planmodifier.StringRequest{
		StateValue: prior,
		PlanValue:  planned,
	}, resp)

	if resp.PlanValue.ValueString() != prior.ValueString() {
		t.Fatalf("expected plan to be collapsed to prior state (%q); got %q",
			prior.ValueString(), resp.PlanValue.ValueString())
	}
}

func TestJSONSemanticEquality_RealDrift(t *testing.T) {
	prior := types.StringValue(`{"a":1}`)
	planned := types.StringValue(`{"a":2}`)

	resp := &planmodifier.StringResponse{PlanValue: planned}
	jsonSemanticEqualityModifier{}.PlanModifyString(context.Background(), planmodifier.StringRequest{
		StateValue: prior,
		PlanValue:  planned,
	}, resp)

	if resp.PlanValue.ValueString() != planned.ValueString() {
		t.Fatalf("expected plan to remain unchanged on real drift; got %q",
			resp.PlanValue.ValueString())
	}
}

func TestJSONSemanticEquality_LargeIntegerChange(t *testing.T) {
	// Above 2^53, float64 makes these two numbers equal.
	prior := types.StringValue(`{"channel":12345678901234567890}`)
	planned := types.StringValue(`{"channel":12345678901234567891}`)

	resp := &planmodifier.StringResponse{PlanValue: planned}
	jsonSemanticEqualityModifier{}.PlanModifyString(context.Background(), planmodifier.StringRequest{
		StateValue: prior,
		PlanValue:  planned,
	}, resp)

	if resp.PlanValue.ValueString() != planned.ValueString() {
		t.Fatalf("the change of a large integer was suppressed; got %q", resp.PlanValue.ValueString())
	}
}

func TestJSONEqual(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{`{"a":1,"b":[1,2]}`, ` { "b" : [1,2], "a" : 1 } `, true},
		{`{"a":1}`, `{"a":1.0}`, true},
		{`{"a":1}`, `{"a":1e0}`, true},
		{`{"a":100}`, `{"a":1E2}`, true},
		{`{"a":0}`, `{"a":-0}`, true},
		{`{"a":12345678901234567890}`, `{"a":12345678901234567890.0}`, true},
		// float64 makes the numbers of each of these pairs equal.
		{`{"a":12345678901234567890}`, `{"a":12345678901234567891}`, false},
		{`{"a":0.1}`, `{"a":0.10000000000000001}`, false},
		// A huge exponent costs no time.
		{`{"a":1e999999}`, `{"a":1e999999}`, true},
		{`{"a":1e999999}`, `{"a":1e999998}`, false},
		{`{"a":1}`, `{"a":"1"}`, false},
		{`{"a":true}`, `{"a":"true"}`, false},
		{`[1,2]`, `[2,1]`, false},
		{`[1,2]`, `[1,2,3]`, false},
		{`{"a":null}`, `{}`, false},
		{`{"a":null}`, `{"a":null}`, true},
		{`{"a":1}`, `{"a":1,"b":2}`, false},
		{`{"a":{"b":[{"c":1}]}}`, `{"a":{"b":[{"c":1.00}]}}`, true},
		{`{"a":{"b":[{"c":1}]}}`, `{"a":{"b":[{"c":2}]}}`, false},
		{`{"a":[]}`, `{"a":{}}`, false},
	}
	for _, tc := range cases {
		for _, pair := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
			got, err := jsonEqual(pair[0], pair[1])
			if err != nil {
				t.Errorf("jsonEqual(%s, %s): %v", pair[0], pair[1], err)
				continue
			}
			if got != tc.want {
				t.Errorf("jsonEqual(%s, %s) = %v, want %v", pair[0], pair[1], got, tc.want)
			}
		}
	}
	for _, bad := range []string{``, `{"a":`, `{"a":1}}`, `{"a":1} {}`, `{"a":1} x`} {
		if _, err := jsonEqual(bad, `{"a":1}`); err == nil {
			t.Errorf("jsonEqual(%q, ...) gave no error", bad)
		}
	}
}
