# Upload a logo kept next to the configuration, and use it as a space avatar.
resource "matrix_media" "logo" {
  source = "${path.module}/logo.png"
}

resource "matrix_space" "team" {
  name       = "Platform Team"
  avatar_url = matrix_media.logo.content_uri
}

# Or take the file from an HTTP or HTTPS URL. The provider downloads it on
# every plan, and uploads it again only when its content changes.
resource "matrix_media" "bot_avatar" {
  source_url = "https://example.com/assets/bot.png"
}

resource "matrix_user_profile" "bot" {
  display_name = "Platform Bot"
  avatar_url   = matrix_media.bot_avatar.content_uri
}
