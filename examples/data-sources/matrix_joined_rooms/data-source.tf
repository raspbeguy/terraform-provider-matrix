resource "matrix_space" "team" {
  name = "Team"
}

resource "matrix_room" "ops" {
  name = "Ops"
}

locals {
  # The rooms and spaces that Terraform manages for this account.
  managed_rooms = [matrix_space.team.id, matrix_room.ops.id]
}

# At each plan, warn about the rooms that the account joined but Terraform does
# not manage. In a check block, a failure is a warning, so the plan continues.
check "unmanaged_rooms" {
  data "matrix_joined_rooms" "all" {}

  assert {
    condition     = length(setsubtract(data.matrix_joined_rooms.all.room_ids, local.managed_rooms)) == 0
    error_message = "Joined but not managed: ${join(", ", sort(setsubtract(data.matrix_joined_rooms.all.room_ids, local.managed_rooms)))}."
  }
}
