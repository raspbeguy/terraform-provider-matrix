package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"reflect"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
)

// membershipSatisfiedByModifier suppresses plan-time drift when the current
// (state) membership semantically satisfies the desired (HCL) one. Without it,
// HCL declaring `membership = "invite"` against a server-side `"join"` would
// show a perpetual `join -> invite` diff even though apply would no-op.
//
// The same satisfaction table is used by applyMembership at apply time, so
// plan and apply stay consistent.
type membershipSatisfiedByModifier struct{}

func (membershipSatisfiedByModifier) Description(_ context.Context) string {
	return "Suppresses planned change when the current membership already satisfies the desired one (e.g. \"join\" satisfies \"invite\")."
}
func (m membershipSatisfiedByModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (membershipSatisfiedByModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	if membershipSatisfiedBy(req.PlanValue.ValueString(), req.StateValue.ValueString()) {
		resp.PlanValue = req.StateValue
	}
}

// jsonSemanticEqualityModifier suppresses diff when the prior and planned values are
// semantically equal JSON (same keys/values, different whitespace or key order).
type jsonSemanticEqualityModifier struct{}

func (jsonSemanticEqualityModifier) Description(_ context.Context) string {
	return "Suppresses drift when the old and new JSON values are semantically equal."
}
func (m jsonSemanticEqualityModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (jsonSemanticEqualityModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	if equal, err := jsonEqual(req.StateValue.ValueString(), req.PlanValue.ValueString()); err == nil && equal {
		resp.PlanValue = req.StateValue
	}
}

// jsonEqual reports whether a and b hold the same JSON value, whatever the
// whitespace and the key order.
//
// Numbers compare by value, so 1, 1.0 and 1e0 are equal. They are not decoded
// into float64, which would make two integers above 2^53 that differ in their
// last digits look equal, and a change to such a number would never reach the
// plan.
func jsonEqual(a, b string) (bool, error) {
	va, err := decodeJSONNumbers(a)
	if err != nil {
		return false, err
	}
	vb, err := decodeJSONNumbers(b)
	if err != nil {
		return false, err
	}
	return jsonValuesEqual(va, vb), nil
}

func decodeJSONNumbers(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("text after the JSON value")
	}
	return v, nil
}

// jsonNumberPrecision is wide enough to hold an integer of 300 digits exactly.
// Two different numbers that round to the same value at this precision do not
// occur in practice. big.Float keeps the exponent apart from the digits, so a
// value such as 1e999999999 costs no more memory than 1.
const jsonNumberPrecision = 1024

func jsonValuesEqual(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		if x == y {
			return true
		}
		fx, _, errX := big.ParseFloat(string(x), 10, jsonNumberPrecision, big.ToNearestEven)
		fy, _, errY := big.ParseFloat(string(y), 10, jsonNumberPrecision, big.ToNearestEven)
		return errX == nil && errY == nil && fx.Cmp(fy) == 0
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, vx := range x {
			vy, ok := y[key]
			if !ok || !jsonValuesEqual(vx, vy) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonValuesEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	default:
		// string, bool or nil.
		return reflect.DeepEqual(a, b)
	}
}
