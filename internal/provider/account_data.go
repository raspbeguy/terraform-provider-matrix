package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"maunium.net/go/mautrix/id"
)

// serverManagedAccountData are the account data types that a homeserver keeps
// itself. The specification: "Servers MUST reject setting account data for
// event types that the server manages. Currently, this only includes
// m.fully_read and m.push_rules. This applies to both global and room-specific
// account data." Each value says what to use instead.
var serverManagedAccountData = map[string]string{
	"m.fully_read": "A client moves it with POST /rooms/{roomId}/read_markers.",
	"m.push_rules": "A client changes the push rules through the /pushrules endpoints.",
}

// encryptionAccountData reports whether evtType holds the secrets of end-to-end
// encryption: the secret storage keys, the cross-signing keys and the key
// backup. Destroy writes an empty object, and that would erase them for good:
// the account would lose its cross-signing identity and the key to its old
// encrypted messages. matrix_room_state refuses the events whose clearing
// cannot be undone in the same way (issue #58).
func encryptionAccountData(evtType string) bool {
	return strings.HasPrefix(evtType, "m.secret_storage.") ||
		strings.HasPrefix(evtType, "m.cross_signing.") ||
		evtType == "m.megolm_backup.v1"
}

const encryptionAccountDataWhy = "It holds secrets of end-to-end encryption. The Terraform state would " +
	"hold them, and destroy writes an empty object, which would erase them for good: the account " +
	"would lose its cross-signing identity or the key to its old encrypted messages. Manage it " +
	"with a Matrix client."

// accountDataTypeValidator refuses a type that the homeserver manages, at plan
// time rather than at apply, where the homeserver would refuse it, and a type
// that holds the secrets of end-to-end encryption.
type accountDataTypeValidator struct{}

func (accountDataTypeValidator) Description(_ context.Context) string {
	return "must not be a type that the homeserver manages, or one that holds the secrets of end-to-end encryption"
}
func (v accountDataTypeValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (accountDataTypeValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	name := req.ConfigValue.ValueString()
	if name == "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Empty event type", "event_type must not be empty.")
		return
	}
	if instead, managed := serverManagedAccountData[name]; managed {
		resp.Diagnostics.AddAttributeError(req.Path, "This account data type belongs to the homeserver",
			"The homeserver manages "+name+" itself, and the Matrix specification tells it to refuse "+
				"a client that sets it. "+instead)
		return
	}
	if encryptionAccountData(name) {
		resp.Diagnostics.AddAttributeError(req.Path, "This account data type holds encryption secrets",
			name+": "+encryptionAccountDataWhy)
	}
}

// roomIDValidator requires a room ID, which starts with "!". An empty string
// would otherwise reach the global account data, because the provider reads ""
// as "no room".
type roomIDValidator struct{}

func (roomIDValidator) Description(_ context.Context) string {
	return "must be a room ID, which starts with !"
}
func (v roomIDValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (roomIDValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if value := req.ConfigValue.ValueString(); len(value) < 2 || value[0] != '!' {
		resp.Diagnostics.AddAttributeError(req.Path, "Not a room ID",
			"room_id must be a room ID, such as !abc:example.com, and got \""+value+"\". "+
				"For global account data, leave room_id out, or set it to null.")
	}
}

// accountDataContentValidator requires a JSON object with at least one key.
//
// Account data is a JSON object. An empty object is how matrix_account_data
// removes an entry, because the specification has no way to delete one, so an
// entry that is empty reads as absent: the next refresh would drop the
// resource, and every plan would create it again.
type accountDataContentValidator struct{}

func (accountDataContentValidator) Description(_ context.Context) string {
	return "must be a JSON object with at least one key"
}
func (v accountDataContentValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (accountDataContentValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	var v any
	if err := json.Unmarshal([]byte(req.ConfigValue.ValueString()), &v); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Account data must be a JSON object",
			"content_json is not valid JSON: "+err.Error())
		return
	}
	obj, ok := v.(map[string]any)
	if !ok {
		resp.Diagnostics.AddAttributeError(req.Path, "Account data must be a JSON object",
			"content_json must be a JSON object, such as the result of jsonencode({ key = \"value\" }). "+
				"Account data is always an object.")
		return
	}
	if len(obj) == 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Empty account data",
			"content_json is an empty object. The provider reads an empty object as no entry, "+
				"because that is how it removes one, so the next refresh would drop this resource. "+
				"To remove the entry, destroy the resource.")
	}
}

// accountDataID is the ID of an entry: its type for global account data, and
// <room_id>|<type> for the account data of a room.
func accountDataID(roomID id.RoomID, evtType string) string {
	if roomID == "" {
		return evtType
	}
	return string(roomID) + "|" + evtType
}

// parseAccountDataID reverses accountDataID. A room ID starts with "!" and
// holds no "|", so an ID that starts with "!" and holds a "|" names a room.
// Any other ID is a global type, even one that holds a "|".
func parseAccountDataID(importID string) (id.RoomID, string) {
	if strings.HasPrefix(importID, "!") {
		if roomID, evtType, ok := strings.Cut(importID, "|"); ok {
			return id.RoomID(roomID), evtType
		}
	}
	return "", importID
}

// readAccountData returns the account data of evtType for the account of the
// provider, as JSON with sorted keys. roomID is "" for global account data.
// found is false when the homeserver holds no entry, and when the entry is an
// empty object, which is how matrix_account_data removes one.
func readAccountData(ctx context.Context, c *Client, roomID id.RoomID, evtType string) (content string, found bool, err error) {
	var raw json.RawMessage
	if roomID == "" {
		err = c.MX.GetAccountData(ctx, evtType, &raw)
	} else {
		err = c.MX.GetRoomAccountData(ctx, roomID, evtType, &raw)
	}
	if err != nil {
		if notFoundErr(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return normalizeContent(raw)
}

// describeAccountData names an entry for a message.
func describeAccountData(roomID id.RoomID, evtType string) string {
	if roomID == "" {
		return "the global account data " + evtType
	}
	return "the account data " + evtType + " of room " + string(roomID)
}

// checkNoOtherEntry refuses to create an entry over one that the account
// already holds with other content. Creating would replace it, and the plan
// would show only a creation: an m.ignored_user_list or an m.direct that a
// client wrote would be lost. The same content is adopted, so that a create
// whose answer was lost can run again.
func checkNoOtherEntry(ctx context.Context, c *Client, roomID id.RoomID, evtType, content string) error {
	existing, found, err := readAccountData(ctx, c, roomID, evtType)
	if err != nil {
		return fmt.Errorf("could not check whether the account already holds %s: %w",
			describeAccountData(roomID, evtType), err)
	}
	if !found {
		return nil
	}
	if same, err := jsonEqual(existing, content); err == nil && same {
		return nil
	}
	return fmt.Errorf("the account already holds %s, with other content. Creating this resource would "+
		"replace that content. To manage the entry, import it with the ID %q, then plan again: the plan "+
		"shows the change. To rename a resource, use a moved block",
		describeAccountData(roomID, evtType), accountDataID(roomID, evtType))
}

// lockAccountData serializes the writes of matrix_account_data with c, and
// returns the function that ends the lock.
func lockAccountData(c *Client) func() {
	c.accountDataMu.Lock()
	return c.accountDataMu.Unlock
}

// rememberAccountDataWrite records an entry that a Create or an Update wrote.
// The caller holds lockAccountData.
func rememberAccountDataWrite(c *Client, roomID id.RoomID, evtType string) {
	if c.accountDataWritten == nil {
		c.accountDataWritten = map[string]struct{}{}
	}
	c.accountDataWritten[accountDataID(roomID, evtType)] = struct{}{}
}

// accountDataWrittenHere reports whether a Create or an Update wrote the entry
// with c. The caller holds lockAccountData.
//
// When an entry moves to another resource address without a moved block, for
// example a rename or a new for_each key, Terraform destroys the old address
// and creates the new one with no order between them. If the destroy ran
// second, its empty object would erase what the create had just written, and
// the apply would still succeed. Delete therefore skips an entry that this
// client wrote. The lock makes the check and the write of Delete one step, so
// that a Create cannot write between them.
//
// The provider makes a new client each time that Terraform configures it, so
// an entry written by an earlier command does not count.
func accountDataWrittenHere(c *Client, roomID id.RoomID, evtType string) bool {
	_, written := c.accountDataWritten[accountDataID(roomID, evtType)]
	return written
}

// writeAccountData sets the account data of evtType for the account of the
// provider. content is sent as it is, so numbers keep their exact value.
func writeAccountData(ctx context.Context, c *Client, roomID id.RoomID, evtType string, content json.RawMessage) error {
	if roomID == "" {
		return c.MX.SetAccountData(ctx, evtType, content)
	}
	return c.MX.SetRoomAccountData(ctx, roomID, evtType, content)
}
