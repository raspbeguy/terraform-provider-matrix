# terraform-provider-matrix

[![ci](https://github.com/raspbeguy/terraform-provider-matrix/actions/workflows/ci.yml/badge.svg)](https://github.com/raspbeguy/terraform-provider-matrix/actions/workflows/ci.yml)

A Terraform / OpenTofu provider for managing [Matrix](https://matrix.org) rooms,
spaces, membership, power levels, arbitrary state events, profiles, media and
account data from a user account. Its data sources read the same objects, and
what the homeserver offers, for `check` blocks and preconditions. Built on
[`terraform-plugin-framework`](https://github.com/hashicorp/terraform-plugin-framework)
and [`mautrix-go`](https://github.com/mautrix/go).

**Community room:** [#terraform-provider-matrix](https://matrix.to/#/!qjThJeWXXNnzmAhSIg:gugod.fr?via=gugod.fr)
on Matrix: discussion, questions, bug reports. The room itself is managed by
this provider (power levels, members, aliases, etc., all declared in HCL).

## Features

Resources:

| Resource | Purpose |
|---|---|
| `matrix_room` | Create and manage a room |
| `matrix_space` | Create a space (auto-applies Element's power-level defaults) |
| `matrix_space_child` | Link a room or space under a parent space |
| `matrix_room_member` | Manage one user's membership (idempotent invite/kick/ban/leave/knock) |
| `matrix_room_power_levels` | Full `m.room.power_levels` control, on rooms and spaces |
| `matrix_room_join_rules` | `m.room.join_rules`: public, invite, knock or restricted, with space-gated `restricted` support |
| `matrix_room_server_acl` | `m.room.server_acl`: federation allow and deny lists |
| `matrix_room_alias` | Directory alias management |
| `matrix_room_state` | Arbitrary state-event escape hatch |
| `matrix_user_profile` | Caller's global profile (display name + avatar) |
| `matrix_user_profile_override` | Per-room profile override (different displayname/avatar in a specific room) |
| `matrix_media` | Upload a file from a local path or an HTTP(S) URL, and get the `mxc://` URI that `avatar_url` takes |
| `matrix_account_data` | One entry of the account data of the caller, global or for one room, such as a bot's configuration or `m.ignored_user_list` |

Data sources:

| Data source | Purpose |
|---|---|
| `matrix_whoami` | The account of the access token |
| `matrix_account_data` | One entry of the account data of the caller, such as `m.direct` |
| `matrix_homeserver` | The versions, room versions, capabilities and upload limit of the homeserver, for a `precondition` |
| `matrix_room` | Resolve an alias to a room or space, with its name, topic and avatar |
| `matrix_room_members` | The members of a room or space, for a check of who is in it |
| `matrix_joined_rooms` | The rooms and spaces that the caller joined, for a check of where it is |
| `matrix_room_state` | The state events of one type, for anything without a typed data source |
| `matrix_room_power_levels` | Power levels with the defaults of the specification, and the creators of a version 12 room |
| `matrix_space_children` | The children of a space |
| `matrix_space_parents` | The parent spaces of a room, with the test of the specification applied |
| `matrix_user` | A user's public profile |

A space is a room, so `room_id` in every `matrix_room_*` resource and data
source accepts the ID of a space too.

## Install

Available on both registries:

- HashiCorp Terraform Registry: <https://registry.terraform.io/providers/raspbeguy/matrix>
- OpenTofu Registry: <https://search.opentofu.org/provider/raspbeguy/matrix>

```hcl
terraform {
  required_providers {
    matrix = {
      source  = "raspbeguy/matrix"
      version = "~> 0.7"
    }
  }
}
```

Local development install:

```bash
make install   # builds and drops the binary under ~/.terraform.d/plugins/…
```

## Configure

All provider settings have environment-variable fallbacks.

| Attribute | Env | Required |
|---|---|---|
| `homeserver_url` | `MATRIX_HOMESERVER_URL` | yes |
| `access_token` | `MATRIX_ACCESS_TOKEN` | yes (sensitive) |
| `user_id` | `MATRIX_USER_ID` | no, inferred from `/whoami` |
| `request_timeout` | none | no, defaults to `30s` |

Access tokens come from `/login` or, in Element, All settings → Help & About →
Advanced → Access Token.

```hcl
provider "matrix" {}   # reads MATRIX_* env vars
```

## Usage

```hcl
resource "matrix_space" "team" {
  name            = "Platform Team"
  topic           = "Umbrella space for the platform org"
  preset          = "private_chat"
  room_alias_name = "platform-team"
}

resource "matrix_room" "general" {
  name   = "#general"
  topic  = "Daily chatter"
  preset = "private_chat"
}

resource "matrix_space_child" "general" {
  parent_space_id = matrix_space.team.id
  child_room_id   = matrix_room.general.id
  suggested       = true
}

resource "matrix_room_member" "alice" {
  room_id    = matrix_room.general.id
  user_id    = "@alice:example.com"
  membership = "invite"
}
```

More examples under [`examples/`](./examples).

## Documentation

Per-resource reference lives in [`docs/`](./docs) and is published to the
Terraform / OpenTofu registry automatically on release. Regenerate locally
with:

```bash
make docs
```

## Importing existing rooms & spaces

Every resource supports `terraform import` for adopting state you already have on
the homeserver without recreating it:

```bash
terraform import matrix_room.example '!abcDEF:example.com'
terraform import matrix_space.team '!xyzGHI:example.com'
```

For rooms and spaces, a few attributes have no endpoint that reports them back:
`preset`, `initial_invites`, and `is_direct` on rooms. If your configuration
sets any of them, the first plan after the import shows an in-place update. That
apply changes nothing on the homeserver. It records the declared values, and
every later plan is clean. Everything else, including `room_version`,
`visibility`, `room_alias_name` and `encryption_enabled`, is read back during
the import.

A space is a room whose `creation_content.type` is `m.space`, so both take the
same kind of ID. The provider checks the type and refuses an import into the
wrong resource.

```bash
terraform import matrix_space_child.general '!xyzGHI:example.com|!abcDEF:example.com'
terraform import matrix_room_member.alice '!abcDEF:example.com|@alice:example.com'
terraform import matrix_room_power_levels.general '!abcDEF:example.com'
terraform import matrix_room_join_rules.general '!abcDEF:example.com'
terraform import matrix_room_server_acl.general '!abcDEF:example.com'
terraform import matrix_room_alias.extra '#team-general:example.com'
terraform import matrix_room_state.pins '!abcDEF:example.com|m.room.pinned_events'
terraform import matrix_user_profile.bot '@bot:example.com'
terraform import matrix_user_profile_override.bot_in_oncall '!abcDEF:example.com|@bot:example.com'
terraform import matrix_media.logo 'mxc://example.com/abcDEFghi123'
terraform import matrix_account_data.ignored_users 'm.ignored_user_list'
terraform import matrix_account_data.ops_settings '!abcDEF:example.com|com.example.bot.room_settings'
```

See each resource's docs page for the exact ID format.

## Development

| Target | What it does |
|---|---|
| `make build` | Compile the provider binary |
| `make install` | Build and drop into `~/.terraform.d/plugins/…` |
| `make test` | Run unit tests |
| `make testacc` | Run acceptance tests (`TF_ACC=1`). Needs a live Matrix homeserver. See `ci/compose.synapse.yml` for a disposable one |
| `make docs` | Regenerate `docs/` via `tfplugindocs` |
| `make check-version-pin` | Fail if a published version constraint has fallen behind the latest release tag |
| `make vet` | `go vet ./...` |

Contributions welcome. CI runs on every PR (build, vet, lint, tests, docs
drift, example formatting, the version constraint in the published example,
and the acceptance suite against a containerized Synapse). The acceptance workflow also runs nightly, because the Synapse image
is unpinned.

CI appends `ci/synapse-overrides.yaml` to the generated `homeserver.yaml`
before it runs the suite. It allows directory publication, which a stock
Synapse denies, and raises two rate limits that otherwise make the suite spend
most of its time waiting. Apply the same file to a local homeserver for the
same result.

`make testacc` needs a homeserver it may pollute. A persistent one works: the
aliases each test creates are randomised and cleaned up afterwards, so repeated
runs do not collide. Each run leaves the rooms it made behind, because Matrix
has no way to delete a room and destroy only makes the account leave. Purging
them needs the admin API. One of them is a probe that asks whether the
homeserver lists rooms in its public directory.

## Caveats

- Matrix doesn't let users delete rooms server-side. `terraform destroy` on a
  `matrix_room` or `matrix_space` just makes the bot leave; the room lingers.
- `matrix_room_member.reason` is a transition parameter (only attached to the
  invite/kick/ban event), not reconciled state. It's sent when the membership
  changes and not refreshed on `terraform refresh`.
- Membership transitions are idempotent: re-invoking `invite` on someone who's
  already `join` is a no-op (not a forbidden state event).
- `matrix_room_members` lists the members of one room or space. The members of
  a space are not the members of its child rooms, so read each child room. If
  the account is no longer joined, for example because it left, the homeserver
  can answer with the members at the time its membership changed. The data
  source then reports an error, unless the homeserver confirms with
  `GET /joined_members` that it shows the current members.
- `matrix_room_state`, `matrix_room_power_levels`, `matrix_space_children` and
  `matrix_space_parents` read the whole state of a room, because Matrix has no
  endpoint for the state events of one type. A room with many members gives a
  large response. `matrix_space_parents` also reads each parent space.
- If the account is no longer joined to a room, for example because it left,
  the homeserver can answer with the state at the time its membership changed.
  Those data sources then report an error, unless the homeserver confirms with
  `GET /joined_members` that it shows the current state.
- `matrix_space_parents` leaves out a link to a parent space that the account
  cannot read, as the specification tells clients to do. It lists that parent
  in `unverified_room_ids`.
- `matrix_space_children` lists the direct children of a space only.
- The Matrix specification has no way to delete account data, so destroying a
  `matrix_account_data` writes an empty object. The provider reads an empty
  object as no entry. The homeserver manages `m.fully_read` and `m.push_rules`
  itself, so the resource refuses them. It also refuses the types that hold the
  secrets of end-to-end encryption, because destroy would erase them for good.
- Creating a `matrix_account_data` over an entry that the account already
  holds, with other content, is an error. Creating would replace that content,
  for example a list of ignored users that a client wrote. Import the entry
  first: the plan then shows the change.
- Creating a room is one of two requests the provider will not retry after an
  ambiguous failure. `POST /createRoom` carries no transaction id, so a timeout
  or a gateway error leaves it unknown whether the homeserver made the room, and
  repeating it can make a second one that nothing surfaces. A rate limit is still
  retried, because the homeserver refuses that before doing any work. The error
  tells you which kind of failure it was. A homeserver that refused before it did
  any work made no room, so apply again. An unknown outcome asks you to check the
  homeserver first, and so does a refusal on a request that carried
  `initial_invites`: a homeserver sends invites after it has made the room, so a
  refusal there leaves the room behind.
- A media upload is the other one. Each upload stores a new copy, so a timeout
  or a gateway error is not repeated. Applying again is safe: at worst it leaves
  an unused copy on the homeserver.
- `matrix_media` reads a local `source` on every plan, and compares its content
  with what it uploaded. New content means a new upload with a new `mxc://`
  URI, and every `avatar_url` that refers to `content_uri` follows it. A new
  path with the same content uploads nothing.
- A `source_url` is compared as text, and a plan does not download it. A new
  URL uploads the file again, and a new file at the same URL goes unnoticed.
  The `matrix_media` docs show how to follow such a file with its `ETag`. After
  an import, a plan downloads the URL to compare it with the imported file,
  until an apply records the URL.
- An upload sends what the source holds during apply, so `source` can name a
  file that another resource creates in the same apply. A plan reads the file
  before other resources change it, so a file that another resource rewrites
  needs a `replace_triggered_by` on that resource, as the `matrix_media` docs
  show.
- A plan that cannot read the file at the same path warns and keeps the upload.
  A new path that a plan cannot read yet is uploaded at apply.
- Destroying a `matrix_media` removes it from state only. The Matrix client API
  has no way to delete media, so the file stays on the homeserver.
- A destroy that the homeserver refuses is an error, not a warning. `terraform
  destroy` used to report success over work it never did, so a teardown could
  exit 0 with people still in rooms. The usual cause is power: kicking anyone
  but the account the provider runs as needs the kick level, 50 by default. The
  resource stays in state, so fix the cause and destroy again. Use `terraform
  state rm` to drop it without touching the homeserver. A target the homeserver
  no longer has is still success, since there is nothing left to do.
- `matrix_room_member` is declarative: if a user accepts the invite and later
  leaves the room, the next `terraform apply` will re-invite them, because the HCL
  still says `membership = "invite"`. To stop reconciling, either
  `terraform state rm` the resource (drops it from state, leaves the server
  alone) or add `lifecycle { ignore_changes = [membership] }` on the block
  (initial invite still fires, subsequent leaves are ignored).
- `matrix_space_child` keeps what the space already holds for any of `via`,
  `order` or `suggested` that you leave out. Always set `via`: the specification
  requires it, and a link with none of the three looks identical to a removed
  one, because removal is done by writing empty content. The provider warns at
  plan time.
- `matrix_room.visibility` is re-read on every refresh, so a directory change
  made outside Terraform shows as drift. Synapse denies room directory
  publication by default, through its `room_list_publication_rules`, so a room
  asked to be `public` commonly stays `private`. The provider warns, and because
  the directory keeps its own value, every later plan then shows the difference.
  Declare `visibility` only against a homeserver known to allow publication.
  Leave it out and the room adopts whatever the homeserver decides.
- `matrix_space` creates rooms with Element's space power-level defaults
  (`events_default = 100`, `invite = 50`). Override via a
  `matrix_room_power_levels` resource pointing at the space. Fields that
  resource does not declare keep the space defaults.
- `matrix_room_power_levels` declares fields, not the whole event. Fields you
  leave out keep whatever value the homeserver already has, including keys this
  provider does not model, such as Synapse's `historical`. A declared `users`
  or `events` map is the exception: it replaces that map completely, so that
  you can remove an entry.
- `matrix_room_power_levels` can irreversibly lock the provider's own account
  out of a room. A `users` map that omits that account drops it to
  `users_default`; below `state_default` it can no longer change the room's
  power levels, and `terraform destroy` does not undo it, because power levels
  cannot be deleted. The provider emits a plan-time warning when it detects a
  likely self-lockout. Add `(data.matrix_whoami.me.user_id) = 100` to `users`.
  In room version 12 and later, a room's creator must **not** appear in `users`
  at all: a homeserver rejects any `m.room.power_levels` event that lists one,
  and the creator keeps its power without an entry. The provider reports that at
  plan time.
  Dropping `users_default` below `state_default` does the same thing whenever
  your account has no entry of its own in `users`. Raising `state_default` is
  not a risk on its own: the homeserver refuses any power value above the
  sender's own level, so that apply fails instead.
  This applies to accounts whose power comes from `users`. In room version 12
  and later, the account that created the room keeps its power whatever
  `users` says.
- `matrix_room_server_acl` cannot be undone once it blocks your own server.
  Every remote server then rejects this room's events from you, and rejects a
  corrective ACL too, so the room never federates again. Your own server still
  accepts your events, so local users see no change. The provider refuses a
  plan whose `allow` list denies every server, and warns when it detects a
  likely self-lockout. Check `allow` and `deny` before you apply.
- `matrix_room_alias` moves an alias by removing the mapping and creating it
  again, because an alias points at one room. A failed second step puts the old
  mapping back. A refresh that cannot reach the homeserver is an error rather
  than a missing alias, so a proxy restart cannot drop the resource from state.
- Destroying an alias that a room advertises in `m.room.canonical_alias` is
  usually safe: a homeserver removes it from that event by itself. It does so
  only if the account may send the event, and it deletes the alias either way.
  The provider warns at plan time when the account lacks the level, because the
  room would then advertise an address that no longer resolves.
- `matrix_room_state` refuses an event type that a typed resource owns, and
  names the resource to use instead. Two resources cannot own one event: each
  apply writes one value, each refresh reads the other, and the plan never
  settles. Its destroy clears the event content, because Matrix has no way to
  remove a state event. So it refuses to clear `m.room.power_levels` and
  `m.room.server_acl`, whose clearing locks the room. Use `terraform state rm`
  on such a resource instead.
- `matrix_user_profile_override` only touches the fields you declare. Leave one
  out and the room keeps whatever it shows, normally the global value a
  homeserver copies into `m.room.member` at join. `m.room.member` has no way to
  say "inherit", so setting an attribute to an empty string omits the field and
  the homeserver repopulates it from the global profile: Synapse does this for
  the display name. That is how you stop overriding a field, and while it is set
  that way the provider stops tracking what the room shows for it. Destroying
  the resource leaves the member event alone.
- When using both `matrix_user_profile` and `matrix_user_profile_override`,
  add `depends_on = [matrix_user_profile.<name>]` to the override resource.
  Most homeservers propagate global profile changes to every `m.room.member`
  event, wiping per-room overrides if the global change is applied last; the
  `depends_on` guarantees Terraform applies the override after the global
  profile so it survives.
