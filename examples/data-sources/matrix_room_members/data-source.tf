variable "ops_team" {
  description = "The users that may be in the ops room."
  type        = set(string)
  default     = ["@alice:example.com", "@bob:example.com"]
}

# The account that the provider uses is in the room too.
data "matrix_whoami" "me" {}

locals {
  ops_allowed = setunion(var.ops_team, [data.matrix_whoami.me.user_id])
}

resource "matrix_room" "ops" {
  name   = "Ops"
  preset = "private_chat"
}

# At each plan, warn about the users that joined the ops room but are not in
# the team. In a check block, a failure is a warning, so the plan continues.
check "ops_room_members" {
  data "matrix_room_members" "ops" {
    room_id = matrix_room.ops.id
  }

  assert {
    condition     = length(setsubtract(data.matrix_room_members.ops.joined, local.ops_allowed)) == 0
    error_message = "Not in the ops team: ${join(", ", sort(setsubtract(data.matrix_room_members.ops.joined, local.ops_allowed)))}."
  }
}

# A space works the same way. The list holds the members of the space only,
# not the members of its child rooms.
data "matrix_room_members" "team" {
  room_id = "!team-space:example.com"
}

output "pending_invites" {
  value = [for user, membership in data.matrix_room_members.team.members : user if membership == "invite"]
}
