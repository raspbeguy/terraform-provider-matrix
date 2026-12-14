variable "ops_admins" {
  description = "The users that may be admins of the ops room."
  type        = set(string)
  default     = ["@alice:example.com"]
}

# The account that the provider uses is an admin of the rooms it creates.
data "matrix_whoami" "me" {}

# At each plan, warn about the admins of the ops room that are not in the
# list. In a check block, a failure is a warning, so the plan continues.
check "ops_room_admins" {
  data "matrix_room_power_levels" "ops" {
    room_id = "!ops:example.com"
  }

  assert {
    # The creators of a room of version 12 or later outrank every level.
    condition = length(setsubtract(setunion(
      data.matrix_room_power_levels.ops.creators,
      [for user, level in data.matrix_room_power_levels.ops.users : user if level >= 100],
    ), setunion(var.ops_admins, [data.matrix_whoami.me.user_id]))) == 0
    error_message = "The ops room has admins that are not in var.ops_admins."
  }
}

# The level needed to kick a user from a space.
data "matrix_room_power_levels" "team" {
  room_id = "!team-space:example.com"
}

output "team_kick_level" {
  value = data.matrix_room_power_levels.team.kick
}
