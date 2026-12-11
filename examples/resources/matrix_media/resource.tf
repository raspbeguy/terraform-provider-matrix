# Upload a logo kept next to the configuration, and use it as a space avatar.
# A plan reads the file, and a change of content uploads it again.
resource "matrix_media" "logo" {
  source = "${path.module}/logo.png"
}

resource "matrix_space" "team" {
  name       = "Platform Team"
  avatar_url = matrix_media.logo.content_uri
}

# A file that another resource writes, such as a rendered template. A plan
# reads the file before that resource rewrites it, so replace the media when
# that resource changes.
resource "local_file" "badge" {
  filename = "${path.module}/build/badge.svg"
  content  = templatefile("${path.module}/badge.svg.tftpl", { team = "Platform" })
}

resource "matrix_media" "badge" {
  source       = local_file.badge.filename
  content_type = "image/svg+xml"

  lifecycle {
    replace_triggered_by = [local_file.badge]
  }
}

# Or take the file from an HTTP or HTTPS URL. A plan compares the URL as text
# and downloads nothing, so only a new URL uploads the file again.
resource "matrix_media" "bot_avatar" {
  source_url = "https://example.com/assets/bot.png"
}

resource "matrix_user_profile" "bot" {
  display_name = "Platform Bot"
  avatar_url   = matrix_media.bot_avatar.content_uri
}

# To follow a file that changes at the same URL, ask the server for its ETag
# on every plan, and upload the file again when the ETag changes. The server
# must send an ETag. The Last-Modified header works the same way.
data "http" "banner" {
  url    = "https://example.com/assets/banner.png"
  method = "HEAD"
}

resource "terraform_data" "banner_version" {
  input = data.http.banner.response_headers["Etag"]
}

resource "matrix_media" "banner" {
  source_url = data.http.banner.url

  lifecycle {
    replace_triggered_by = [terraform_data.banner_version]
  }
}

resource "matrix_room" "announcements" {
  name       = "Announcements"
  avatar_url = matrix_media.banner.content_uri
}
