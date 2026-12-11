package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

// TestMembershipSatisfiedBy guards the satisfaction table that drives both
// applyMembership's idempotency check and the plan-time drift suppression.
// Any divergence between these two rule sets reintroduces the perpetual-drift
// bug fixed in v0.3.1.
func TestMembershipSatisfiedBy(t *testing.T) {
	cases := []struct {
		wanted, current string
		want            bool
	}{
		// invite is satisfied by invite or join (already in or being invited).
		{"invite", "invite", true},
		{"invite", "join", true},
		{"invite", "leave", false},
		{"invite", "ban", false},
		{"invite", "knock", false},

		// knock is satisfied by knock, invite, or join.
		{"knock", "knock", true},
		{"knock", "invite", true},
		{"knock", "join", true},
		{"knock", "leave", false},
		{"knock", "ban", false},

		// leave is satisfied by leave or ban (banned is "more left than left").
		//
		// Destroy relies on this. applyMembership returns nil for both, so the
		// already-gone case never reaches an error, which is why Delete can treat
		// every error as a real refusal rather than swallowing it. See issue #45.
		{"leave", "leave", true},
		{"leave", "ban", true},
		{"leave", "invite", false},
		{"leave", "join", false},
		{"leave", "knock", false},

		// ban only satisfies itself.
		{"ban", "ban", true},
		{"ban", "leave", false},
		{"ban", "invite", false},
		{"ban", "join", false},

		// join only satisfies itself; can't promote leave/invite into join.
		{"join", "join", true},
		{"join", "invite", false},
		{"join", "leave", false},
		{"join", "ban", false},

		// Unknown wanted values never satisfy.
		{"weird", "join", false},
		{"", "join", false},
	}
	for _, c := range cases {
		got := membershipSatisfiedBy(c.wanted, c.current)
		if got != c.want {
			t.Errorf("membershipSatisfiedBy(%q, %q) = %v, want %v", c.wanted, c.current, got, c.want)
		}
	}
}

// TestMembershipSatisfiedByModifier_NullGuards covers the IsNull/IsUnknown
// short-circuits in PlanModifyString. Without these, a Create with no prior
// state, or a plan with a not-yet-resolved reference, would panic.
func TestMembershipSatisfiedByModifier_NullGuards(t *testing.T) {
	cases := []struct {
		name             string
		state, plan      types.String
		wantPlanValueStr string // expected plan value after the modifier runs
	}{
		{"state null (Create)", types.StringNull(), types.StringValue("invite"), "invite"},
		{"plan null", types.StringValue("join"), types.StringNull(), ""},
		{"plan unknown", types.StringValue("join"), types.StringUnknown(), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := &planmodifier.StringResponse{PlanValue: c.plan}
			membershipSatisfiedByModifier{}.PlanModifyString(context.Background(),
				planmodifier.StringRequest{StateValue: c.state, PlanValue: c.plan}, resp)
			got := ""
			if !resp.PlanValue.IsNull() && !resp.PlanValue.IsUnknown() {
				got = resp.PlanValue.ValueString()
			}
			if got != c.wantPlanValueStr {
				t.Errorf("plan value = %q, want %q", got, c.wantPlanValueStr)
			}
		})
	}
}

// TestMembershipSatisfiedByModifier_SuppressesSatisfiedDrift confirms the
// happy path: HCL "invite" against state "join" should land at planned "join".
func TestMembershipSatisfiedByModifier_SuppressesSatisfiedDrift(t *testing.T) {
	resp := &planmodifier.StringResponse{PlanValue: types.StringValue("invite")}
	membershipSatisfiedByModifier{}.PlanModifyString(context.Background(),
		planmodifier.StringRequest{
			StateValue: types.StringValue("join"),
			PlanValue:  types.StringValue("invite"),
		}, resp)
	if resp.PlanValue.ValueString() != "join" {
		t.Errorf("expected plan value to collapse to state (\"join\"); got %q", resp.PlanValue.ValueString())
	}
}

// TestMembershipSatisfiedByModifier_PassesRealDrift confirms a genuine
// transition (e.g. leave -> invite) is not suppressed.
func TestMembershipSatisfiedByModifier_PassesRealDrift(t *testing.T) {
	resp := &planmodifier.StringResponse{PlanValue: types.StringValue("invite")}
	membershipSatisfiedByModifier{}.PlanModifyString(context.Background(),
		planmodifier.StringRequest{
			StateValue: types.StringValue("leave"),
			PlanValue:  types.StringValue("invite"),
		}, resp)
	if resp.PlanValue.ValueString() != "invite" {
		t.Errorf("expected plan value unchanged on real drift; got %q", resp.PlanValue.ValueString())
	}
}

// memberServer answers the m.room.member read with a scripted reply, accepts
// every membership change, and records what arrived. The recorded requests are
// the point: an error alone does not say whether a transition was sent.
type memberServer struct {
	t          *testing.T
	readStatus int    // status of the m.room.member read
	readBody   string // body of the m.room.member read
	seen       []string
}

func (s *memberServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.seen = append(s.seen, r.Method+" "+r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/state/m.room.member/"):
		w.WriteHeader(s.readStatus)
		_, _ = w.Write([]byte(s.readBody))
	case r.Method == http.MethodPost:
		_, _ = w.Write([]byte(`{"room_id":"!room:example.com"}`))
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestApplyMembershipReadFailure covers the read that applyMembership does
// before it acts. It used to ignore every error, so a failed read looked like no
// membership at all, and the transition went out anyway.
func TestApplyMembershipReadFailure(t *testing.T) {
	const (
		caller = "@bot:example.com"
		other  = "@alice:example.com"
	)
	cases := []struct {
		name       string
		readStatus int
		readBody   string
		user       string
		target     string
		wantErr    string   // substring; "" means success
		wantSeen   []string // requests after the read
	}{
		{
			name:       "server error stops an invite",
			readStatus: http.StatusInternalServerError,
			readBody:   `{"errcode":"M_UNKNOWN","error":"boom"}`,
			user:       other, target: "invite",
			wantErr: "could not read the current membership",
		},
		{
			name:       "server error stops a kick on destroy",
			readStatus: http.StatusInternalServerError,
			readBody:   `{"errcode":"M_UNKNOWN","error":"boom"}`,
			user:       other, target: "leave",
			wantErr: "could not read the current membership",
		},
		{
			// A homeserver refuses the read to an account that is not in the
			// room, and that is the account that joins for itself.
			name:       "forbidden read still lets the caller join",
			readStatus: http.StatusForbidden,
			readBody:   `{"errcode":"M_FORBIDDEN","error":"not in room"}`,
			user:       caller, target: "join",
			wantSeen: []string{"POST join"},
		},
		{
			name:       "missing member event still invites",
			readStatus: http.StatusNotFound,
			readBody:   `{"errcode":"M_NOT_FOUND","error":"no such event"}`,
			user:       other, target: "invite",
			wantSeen: []string{"POST invite"},
		},
		{
			// The member controls every other field of its own event, and a
			// bad type there used to block the ban meant for it.
			name:       "malformed member event still bans",
			readStatus: http.StatusOK,
			readBody:   `{"membership":"join","displayname":42,"avatar_url":["x"]}`,
			user:       other, target: "ban",
			wantSeen: []string{"POST ban"},
		},
		{
			name:       "satisfied membership sends nothing",
			readStatus: http.StatusOK,
			readBody:   `{"membership":"join"}`,
			user:       other, target: "invite",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			handler := &memberServer{t: t, readStatus: c.readStatus, readBody: c.readBody}
			srv := httptest.NewServer(handler)
			defer srv.Close()
			mcli, err := mautrix.NewClient(srv.URL, caller, "token")
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			// No retries, so the recorded request list is exactly what
			// applyMembership asked for.
			mcli.DefaultHTTPRetries = 0

			err = applyMembership(context.Background(), &Client{MX: mcli},
				id.RoomID("!room:example.com"), id.UserID(c.user), c.target, "")

			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
				t.Fatalf("error = %v, want one containing %q", err, c.wantErr)
			}
			got := handler.seen[1:]
			if strings.Join(got, ",") != strings.Join(c.wantSeen, ",") {
				t.Errorf("requests after the read = %v, want %v", got, c.wantSeen)
			}
		})
	}
}

// TestFailedReadFailsDestroy checks that a failed read reaches the destroy
// diagnostics as an error. failedDestroy ignores a 404, and the read error is
// wrapped, so a wrapped 500 must not pass for one.
func TestFailedReadFailsDestroy(t *testing.T) {
	handler := &memberServer{t: t, readStatus: http.StatusInternalServerError,
		readBody: `{"errcode":"M_UNKNOWN","error":"boom"}`}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0

	err = applyMembership(context.Background(), &Client{MX: mcli},
		id.RoomID("!room:example.com"), id.UserID("@alice:example.com"), "leave", "")
	var diags diag.Diagnostics
	failedDestroy(&diags, "Membership cleanup on destroy failed", err)
	if !diags.HasError() {
		t.Fatalf("a failed read on destroy produced no error: %v", diags)
	}
}

// TestReadMembershipIgnoresOtherFields covers the read that Read and
// applyMembership share. Only membership is decoded, so a member event with a
// badly typed field still gives its membership instead of failing every refresh.
func TestReadMembershipIgnoresOtherFields(t *testing.T) {
	handler := &memberServer{t: t, readStatus: http.StatusOK,
		readBody: `{"membership":"join","displayname":42,"avatar_url":["x"],"is_direct":"yes"}`}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0

	membership, found, err := readMembership(context.Background(), &Client{MX: mcli},
		id.RoomID("!room:example.com"), id.UserID("@alice:example.com"))
	if err != nil || !found || membership != "join" {
		t.Fatalf("readMembership = (%q, %v, %v), want (\"join\", true, nil)", membership, found, err)
	}
}
