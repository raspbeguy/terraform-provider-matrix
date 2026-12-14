resource "matrix_space" "team" {
  name = "Team"
}

resource "matrix_room" "general" {
  name = "General"
}

resource "matrix_room" "random" {
  name = "Random"
}

resource "matrix_space_child" "team" {
  for_each = {
    general = matrix_room.general.id
    random  = matrix_room.random.id
  }
  parent_space_id = matrix_space.team.id
  child_room_id   = each.value
  via             = ["example.com"]
}

# At each plan, warn about the children that someone added by hand, for
# example in Element. In a check block, a failure is a warning, so the plan
# continues.
check "team_space_children" {
  data "matrix_space_children" "team" {
    space_id = matrix_space.team.id
  }

  assert {
    condition     = length(setsubtract(data.matrix_space_children.team.room_ids, values(matrix_space_child.team)[*].child_room_id)) == 0
    error_message = "Not managed here: ${join(", ", sort(setsubtract(data.matrix_space_children.team.room_ids, values(matrix_space_child.team)[*].child_room_id)))}."
  }
}

# The suggested children of a space that this configuration does not manage.
data "matrix_space_children" "community" {
  space_id = "!community-space:example.com"
}

output "suggested_rooms" {
  value = [for room_id, child in data.matrix_space_children.community.children : room_id if child.suggested]
}
