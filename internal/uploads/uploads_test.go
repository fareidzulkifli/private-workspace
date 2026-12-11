package uploads

import "testing"

func TestIsUploadKey(t *testing.T) {
	valid := []string{
		"uploads/0b5c7f2e-1a2b-4c3d-9e8f-001122334455",
		"uploads/0b5c7f2e-1a2b-4c3d-9e8f-001122334455.png",
		"uploads/file_name.tar.gz",
	}
	invalid := []string{
		"",
		"uploads/",
		"uploads/a/b",
		"uploads/../secret",
		"uploads/..",
		"uploads/.hidden",
		"uploads/a..b",
		"uploads/a\\b",
		"uploads/a b",
		"Uploads/x",
		"/uploads/x",
		"backups/daily/db.gz",
		"uploads/é",
	}
	for _, key := range valid {
		if !IsUploadKey(key) {
			t.Errorf("IsUploadKey(%q) = false, want true", key)
		}
	}
	for _, key := range invalid {
		if IsUploadKey(key) {
			t.Errorf("IsUploadKey(%q) = true, want false", key)
		}
	}
}

func TestUploadExtKeepsPresignedKeysValid(t *testing.T) {
	cases := map[string]string{
		"photo.PNG":            "PNG",
		"archive.tar.gz":       "gz",
		"noext":                "",
		"weird.ext with space": "",
		"bad.p/ng":             "",
		"x.0123456789abcdefg":  "",
		"résumé.pdf":           "pdf",
		"evil..":               "",
	}
	for filename, want := range cases {
		got := uploadExt(filename)
		if got != want {
			t.Errorf("uploadExt(%q) = %q, want %q", filename, got, want)
		}
		key := UploadKeyPrefix + "0b5c7f2e-1a2b-4c3d-9e8f-001122334455"
		if got != "" {
			key += "." + got
		}
		if !IsUploadKey(key) {
			t.Errorf("presigned key %q for %q is not a valid upload key", key, filename)
		}
	}
}
