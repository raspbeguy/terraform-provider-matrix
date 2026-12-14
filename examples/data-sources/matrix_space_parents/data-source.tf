data "matrix_space_parents" "general" {
  room_id = "!general:example.com"
}

# The parent spaces whose link passed the test of the specification.
output "parents" {
  value = data.matrix_space_parents.general.room_ids
}

# The parents that the room names as its main ones.
output "canonical_parents" {
  value = [for space_id, parent in data.matrix_space_parents.general.parents : space_id if parent.canonical]
}

# The parent spaces that the account cannot read, so their link is not checked.
output "unverified_parents" {
  value = data.matrix_space_parents.general.unverified_room_ids
}
