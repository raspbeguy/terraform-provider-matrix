# The import ID is the mxc:// URI of a file already on the homeserver. The
# provider downloads it once, so that the first plan compares it with the
# configured source instead of uploading it again.
terraform import matrix_media.logo 'mxc://example.com/abcDEFghi123'
