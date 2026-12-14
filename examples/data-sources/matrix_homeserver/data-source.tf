data "matrix_homeserver" "this" {}

# Stop the plan when the homeserver does not offer the room version.
resource "matrix_room" "ops" {
  name         = "Ops"
  room_version = "12"

  lifecycle {
    precondition {
      condition     = contains(keys(data.matrix_homeserver.this.room_versions), "12")
      error_message = "The homeserver does not offer room version 12."
    }
  }
}

# A capability without an attribute of its own. The specification gives the
# default when the homeserver does not advertise it: true for this one.
locals {
  can_change_password = try(jsondecode(data.matrix_homeserver.this.capabilities_json)["m.change_password"].enabled, true)
}

output "max_upload_size" {
  value = data.matrix_homeserver.this.max_upload_size
}
