package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// rawStateEvent keeps the content as bytes, so that one field of the wrong type
// in one event does not fail the whole response.
type rawStateEvent struct {
	Type     string          `json:"type"`
	StateKey *string         `json:"state_key"`
	Sender   string          `json:"sender"`
	Content  json.RawMessage `json:"content"`
}

// roomState is the whole state of a room, as GET /state returns it.
type roomState []rawStateEvent

// get returns the event of evtType with stateKey, or nil.
func (s roomState) get(evtType, stateKey string) *rawStateEvent {
	for i := range s {
		if s[i].Type == evtType && s[i].StateKey != nil && *s[i].StateKey == stateKey {
			return &s[i]
		}
	}
	return nil
}

// ofType returns the events of evtType, each with a state key.
func (s roomState) ofType(evtType string) []rawStateEvent {
	var out []rawStateEvent
	for _, evt := range s {
		if evt.Type == evtType && evt.StateKey != nil {
			out = append(out, evt)
		}
	}
	return out
}

// readRoomState returns the whole state of roomID. noun is "room" or "space",
// and only changes the messages.
//
// No endpoint returns the state events of one type, so the data sources read
// the whole state. It holds the account's own m.room.member, and stateIsCurrent
// uses it to tell whether the state is current. State that may not be current
// gives a *notJoinedError.
//
// A refusal keeps the homeserver's error, so forbiddenErr still recognizes it,
// and adds what to do about it.
func readRoomState(ctx context.Context, c *Client, roomID id.RoomID, noun string) (roomState, error) {
	var state roomState
	_, err := c.MX.MakeRequest(ctx, http.MethodGet, c.MX.BuildClientURL("v3", "rooms", roomID, "state"), nil, &state)
	if err != nil {
		if forbiddenErr(err) {
			return nil, fmt.Errorf("%w\n\nA homeserver shows the state of a %s to an account that is in it, "+
				"and to anyone when its history visibility is world_readable. Make %s join the %s, "+
				"or remove this data source", err, noun, c.MX.UserID, noun)
		}
		return nil, err
	}
	var own string
	if evt := state.get(event.StateMember.Type, string(c.MX.UserID)); evt != nil {
		var m membershipOnly
		if err := json.Unmarshal(evt.Content, &m); err != nil {
			return nil, fmt.Errorf("the m.room.member event for %s is not valid: %w", c.MX.UserID, err)
		}
		own = string(m.Membership)
	}
	current, err := stateIsCurrent(ctx, c, roomID, own)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, &notJoinedError{userID: c.MX.UserID, roomID: roomID, membership: own, what: "state", noun: noun}
	}
	return state, nil
}

// membershipIn returns the membership of user in state, or "" when the state
// holds none or holds one that is not valid.
func membershipIn(state roomState, user string) string {
	evt := state.get(event.StateMember.Type, user)
	if evt == nil {
		return ""
	}
	var m membershipOnly
	if json.Unmarshal(evt.Content, &m) != nil {
		return ""
	}
	return string(m.Membership)
}

// parseVia returns the servers of a space link, and false when clients ignore
// the link. A link needs a via that is a non-empty list of strings: that is the
// test Synapse applies in _has_valid_via, and an empty content is how
// matrix_space_child removes a link.
func parseVia(raw json.RawMessage) ([]string, bool) {
	// Pointers, because JSON null decodes into a string without an error.
	var via []*string
	if err := json.Unmarshal(raw, &via); err != nil || len(via) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(via))
	for _, server := range via {
		if server == nil {
			return nil, false
		}
		out = append(out, *server)
	}
	return out, true
}

// jsonTrue reports whether raw is the JSON value true. The specification reads
// a flag of any other type as false.
func jsonTrue(raw json.RawMessage) bool {
	var b bool
	return json.Unmarshal(raw, &b) == nil && b
}

// roomVersionRules says how a room version names its creators and writes its
// power levels.
type roomVersionRules struct {
	// Version 12 and later: the creators outrank every level, and the users
	// map must not list them.
	privilegedCreators bool
	// Versions 1 to 10: m.room.create names the creator. Version 11 removed the
	// field, and the creator is the sender of the event.
	creatorInContent bool
	// Versions 1 to 9: a level can be a string, such as "50".
	stringLevels bool
	// Versions 1 to 5: a level can be a number with a fraction, such as 50.0.
	floatLevels bool
}

// rulesForRoomVersion uses the rules of mautrix, like the matrix_room_power_levels
// resource. A version that mautrix does not know gets the rules of the newest
// version, so a room of a new or experimental version still reads.
func rulesForRoomVersion(version string) roomVersionRules {
	rv := id.RoomVersion(version)
	return roomVersionRules{
		privilegedCreators: rv.PrivilegedRoomCreators(),
		creatorInContent:   rv.CreatorInContent(),
		stringLevels:       !rv.ValidatePowerLevelInts(),
		floatLevels:        !rv.ForbidFloatsAndBigInts(),
	}
}

// powerLevels holds the levels of a room, with the defaults of the
// specification filled in.
type powerLevels struct {
	// Creators are the creators that outrank every level, in room version 12
	// and later. Empty for an older room.
	Creators      []string
	Users         map[string]int64
	UsersDefault  int64
	EventsDefault int64
	StateDefault  int64
	Ban           int64
	Kick          int64
	Redact        int64
	Invite        int64
	Events        map[string]int64
	Notifications map[string]int64
}

// maySendState reports whether user may send a state event of evtType.
func (pl *powerLevels) maySendState(user, evtType string) bool {
	for _, creator := range pl.Creators {
		if creator == user {
			return true
		}
	}
	level, ok := pl.Users[user]
	if !ok {
		level = pl.UsersDefault
	}
	required, ok := pl.Events[evtType]
	if !ok {
		required = pl.StateDefault
	}
	return level >= required
}

// rawPowerLevels keeps each level as bytes, because a room before version 10
// can hold a level as a string.
type rawPowerLevels struct {
	Users         map[string]json.RawMessage `json:"users"`
	UsersDefault  json.RawMessage            `json:"users_default"`
	Events        map[string]json.RawMessage `json:"events"`
	EventsDefault json.RawMessage            `json:"events_default"`
	StateDefault  json.RawMessage            `json:"state_default"`
	Ban           json.RawMessage            `json:"ban"`
	Kick          json.RawMessage            `json:"kick"`
	Redact        json.RawMessage            `json:"redact"`
	Invite        json.RawMessage            `json:"invite"`
	Notifications map[string]json.RawMessage `json:"notifications"`
}

// parseLevel reads one level. An absent level gives def.
func parseLevel(raw json.RawMessage, rules roomVersionRules, def int64) (int64, error) {
	if len(raw) == 0 {
		return def, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, err
	}
	switch x := v.(type) {
	case nil:
		return def, nil
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, nil
		}
		if rules.floatLevels {
			// Synapse reads such a level with int(), which drops the fraction.
			f, err := x.Float64()
			if err != nil || math.IsNaN(f) || f < math.MinInt64 || f >= math.MaxInt64 {
				return 0, fmt.Errorf("%s is not a number in the range of a level", raw)
			}
			return int64(f), nil
		}
	case string:
		if rules.stringLevels {
			return strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		}
	}
	return 0, fmt.Errorf("%s is not an integer", raw)
}

func parseLevelMap(raw map[string]json.RawMessage, rules roomVersionRules, what string) (map[string]int64, error) {
	out := make(map[string]int64, len(raw))
	for key, value := range raw {
		level, err := parseLevel(value, rules, 0)
		if err != nil {
			return nil, fmt.Errorf("%s[%q]: %w", what, key, err)
		}
		out[key] = level
	}
	return out, nil
}

// computePowerLevels reads the levels of a room from its state.
func computePowerLevels(state roomState, roomID id.RoomID) (*powerLevels, error) {
	createEvt := state.get(event.StateCreate.Type, "")
	if createEvt == nil {
		return nil, fmt.Errorf("the state of %s has no m.room.create event", roomID)
	}
	var create struct {
		RoomVersion        *string  `json:"room_version"`
		Creator            *string  `json:"creator"`
		AdditionalCreators []string `json:"additional_creators"`
	}
	if err := json.Unmarshal(createEvt.Content, &create); err != nil {
		return nil, fmt.Errorf("the m.room.create event of %s is not valid: %w", roomID, err)
	}
	version := "1" // The default of the specification.
	if create.RoomVersion != nil {
		version = *create.RoomVersion
	}
	rules := rulesForRoomVersion(version)

	pl := &powerLevels{
		Creators:      []string{},
		Users:         map[string]int64{},
		Events:        map[string]int64{},
		Notifications: map[string]int64{},
	}
	creator := createEvt.Sender
	if rules.creatorInContent && create.Creator != nil {
		creator = *create.Creator
	}
	if rules.privilegedCreators {
		seen := map[string]bool{}
		for _, user := range append([]string{createEvt.Sender}, create.AdditionalCreators...) {
			if !seen[user] {
				seen[user] = true
				pl.Creators = append(pl.Creators, user)
			}
		}
		sort.Strings(pl.Creators)
	}

	plEvt := state.get(event.StatePowerLevels.Type, "")
	if plEvt == nil {
		// The specification: without the event, the creator has 100, every
		// other user has 0, and state_default is 50, as Synapse does in
		// get_send_level. In version 12 the creators outrank everyone anyway.
		if !rules.privilegedCreators {
			pl.Users[creator] = 100
		}
		pl.StateDefault, pl.Ban, pl.Kick, pl.Redact = 50, 50, 50, 50
		pl.Notifications["room"] = 50
		return pl, nil
	}

	var raw rawPowerLevels
	var err error
	if err := json.Unmarshal(plEvt.Content, &raw); err != nil {
		return nil, fmt.Errorf("the m.room.power_levels event of %s is not valid: %w", roomID, err)
	}
	invalid := func(err error) error {
		return fmt.Errorf("the m.room.power_levels event of %s is not valid: %w", roomID, err)
	}
	for _, f := range []struct {
		name string
		raw  json.RawMessage
		def  int64
		dst  *int64
	}{
		{"users_default", raw.UsersDefault, 0, &pl.UsersDefault},
		{"events_default", raw.EventsDefault, 0, &pl.EventsDefault},
		{"state_default", raw.StateDefault, 50, &pl.StateDefault},
		{"ban", raw.Ban, 50, &pl.Ban},
		{"kick", raw.Kick, 50, &pl.Kick},
		{"redact", raw.Redact, 50, &pl.Redact},
		{"invite", raw.Invite, 0, &pl.Invite},
	} {
		level, err := parseLevel(f.raw, rules, f.def)
		if err != nil {
			return nil, invalid(fmt.Errorf("%s: %w", f.name, err))
		}
		*f.dst = level
	}
	if pl.Users, err = parseLevelMap(raw.Users, rules, "users"); err != nil {
		return nil, invalid(err)
	}
	if pl.Events, err = parseLevelMap(raw.Events, rules, "events"); err != nil {
		return nil, invalid(err)
	}
	if pl.Notifications, err = parseLevelMap(raw.Notifications, rules, "notifications"); err != nil {
		return nil, invalid(err)
	}
	if _, ok := pl.Notifications["room"]; !ok {
		pl.Notifications["room"] = 50
	}
	return pl, nil
}
