package provider

import (
	"context"
	"fmt"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// stateIsCurrent reports whether the state that a homeserver shows the account
// in roomID is current. membership is the account's own membership in that
// state, or "" when the state holds none.
//
// With join, or with no membership at all, the state is current: an account
// that was never in a world_readable room sees the current state. Any other
// membership can mean old state. Synapse answers an account that left with the
// state at its leave event (get_state_events and get_room_data run with
// allow_departed_users=True), and another homeserver can do the same for any
// membership that is not join. But Synapse also serves the current state to an
// account that left and forgot a world_readable room, or that is banned from
// one, and the account's own membership looks the same in both cases.
//
// GET /joined_members tells the cases apart on Synapse: get_joined_members
// answers only when the homeserver serves the current state, and refuses an
// account that left without forgetting the room. The specification lets a
// homeserver refuse it to anyone who is not joined. A refusal reads as "not
// current", which is the safe answer.
func stateIsCurrent(ctx context.Context, c *Client, roomID id.RoomID, membership string) (bool, error) {
	if membership == "" || membership == string(event.MembershipJoin) {
		return true, nil
	}
	if _, err := c.MX.JoinedMembers(ctx, roomID); err != nil {
		if forbiddenErr(err) {
			return false, nil
		}
		return false, fmt.Errorf("could not check whether the homeserver shows the current state of %s: %w", roomID, err)
	}
	return true, nil
}
