package provider

import (
	"fmt"

	"maunium.net/go/mautrix/id"
)

// notJoinedError reports state that may not be current, because the account is
// not joined to the room and the homeserver did not confirm that it shows the
// current state.
type notJoinedError struct {
	userID     id.UserID
	roomID     id.RoomID
	membership string
	what       string // "members" or "state"
	noun       string // "room" or "space"
}

func (e *notJoinedError) Error() string {
	return fmt.Sprintf("%s is not in %s: its membership is %q. A homeserver can answer an account that "+
		"is no longer joined with the %s at the time its membership changed, not the current %s, and "+
		"this homeserver did not confirm that it shows the current %s. Make the account join the %s, "+
		"or remove this data source", e.userID, e.roomID, e.membership, e.what, e.what, e.what, e.noun)
}
