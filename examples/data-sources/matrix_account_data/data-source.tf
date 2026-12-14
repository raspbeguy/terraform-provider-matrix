# m.direct maps each user to the direct chats that the account has with them.
data "matrix_account_data" "direct" {
  event_type = "m.direct"
}

locals {
  # content_json is null when the account has no direct chats.
  direct_chats = try(jsondecode(data.matrix_account_data.direct.content_json), {})
}

output "direct_chats_with_alice" {
  value = lookup(local.direct_chats, "@alice:example.com", [])
}
