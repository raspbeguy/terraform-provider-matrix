# A configuration that a bot reads from its own account data.
resource "matrix_account_data" "bot_config" {
  event_type = "com.example.bot.config"
  content_json = jsonencode({
    command_prefix = "!"
    admins         = ["@alice:example.com"]
  })
}

# Make the homeserver hide the events of a user from this account. The list
# replaces the one that clients keep. If the account already ignores users,
# import the entry first: the plan then shows the users that leave the list.
resource "matrix_account_data" "ignored_users" {
  event_type = "m.ignored_user_list"
  content_json = jsonencode({
    ignored_users = {
      "@spammer:example.org" = {}
    }
  })
}

# The settings of one room, private to this account.
resource "matrix_account_data" "ops_settings" {
  room_id      = "!ops:example.com"
  event_type   = "com.example.bot.room_settings"
  content_json = jsonencode({ digest = "daily" })
}
