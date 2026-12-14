# The pinned messages of a room.
data "matrix_room_state" "pinned" {
  room_id    = "!ops:example.com"
  event_type = "m.room.pinned_events"
}

output "pinned_event_ids" {
  value = try(jsondecode(data.matrix_room_state.pinned.events[""].content_json).pinned, [])
}

# The creator of a room. Since room version 11, it is the sender of
# m.room.create.
data "matrix_room_state" "create" {
  room_id    = "!ops:example.com"
  event_type = "m.room.create"
}

output "ops_creator" {
  value = data.matrix_room_state.create.events[""].sender
}

# The children of a space that are spaces too. Each read gets the whole state
# of one child room.
data "matrix_space_children" "team" {
  space_id = "!team-space:example.com"
}

data "matrix_room_state" "team_child_create" {
  for_each   = data.matrix_space_children.team.room_ids
  room_id    = each.value
  event_type = "m.room.create"
}

output "team_sub_spaces" {
  value = [
    for room_id, state in data.matrix_room_state.team_child_create : room_id
    if try(jsondecode(state.events[""].content_json).type, null) == "m.space"
  ]
}
