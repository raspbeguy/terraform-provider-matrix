# Global account data: the event type.
terraform import matrix_account_data.bot_config 'com.example.bot.config'
terraform import matrix_account_data.ignored_users 'm.ignored_user_list'

# The account data of a room: <room_id>|<event_type>.
terraform import matrix_account_data.ops_settings '!ops:example.com|com.example.bot.room_settings'
