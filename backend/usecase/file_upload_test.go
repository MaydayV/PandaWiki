package usecase

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"log/slog"
	"mime/multipart"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	repopg "github.com/chaitin/panda-wiki/repo/pg"
	storepg "github.com/chaitin/panda-wiki/store/pg"
)

func buildTestMultipartHeader(t *testing.T, filename string, payload []byte) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, writer.Boundary()).ReadForm(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = form.RemoveAll() })
	return form.File["file"][0]
}

func newTestFileUsecaseWithDeniedExt(t *testing.T, deniedJSON string) *FileUsecase {
	t.Helper()
	db, err := gorm.Open(postgres.Open("host=localhost dbname=unused"), &gorm.Config{DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Callback().Query().Replace("gorm:query", func(tx *gorm.DB) {
		setting := tx.Statement.Dest.(*domain.SystemSetting)
		setting.Value = []byte(deniedJSON)
		tx.RowsAffected = 1
	}); err != nil {
		t.Fatal(err)
	}
	logger := &log.Logger{Logger: slog.Default()}
	return &FileUsecase{
		logger:            logger,
		systemSettingRepo: repopg.NewSystemSettingRepo(&storepg.DB{DB: db}, logger),
	}
}

func TestUploadImageFileRejectsDeniedOriginalAndDetectedExtensions(t *testing.T) {
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}

	for _, denied := range []string{"jpg", "png"} {
		t.Run(denied, func(t *testing.T) {
			u := newTestFileUsecaseWithDeniedExt(t, `{"denied_extensions":["`+denied+`"]}`)
			fh := buildTestMultipartHeader(t, "blocked.JPG", pngBuf.Bytes())

			key, err := u.UploadImageFile(context.Background(), "kb", fh)
			if err == nil || !strings.Contains(err.Error(), "'."+denied+"' is not allowed") {
				t.Fatalf("expected denied %s extension, got key=%q err=%v", denied, key, err)
			}
			if key != "" {
				t.Fatalf("rejected upload returned key %q", key)
			}
		})
	}
}

func TestUploadImageFileRejectsOversizeAndSpoofedContent(t *testing.T) {
	t.Run("oversize", func(t *testing.T) {
		u := &FileUsecase{}
		fh := &multipart.FileHeader{
			Filename: "huge.png",
			Size:     MaxUploadImageSize + 1,
		}
		key, err := u.UploadImageFile(context.Background(), "kb", fh)
		if err == nil || !strings.Contains(err.Error(), "10 MiB") {
			t.Fatalf("expected oversize error, got key=%q err=%v", key, err)
		}
	})

	for _, tc := range []struct {
		name     string
		filename string
		payload  []byte
	}{
		{
			name:     "html spoofed as png",
			filename: "evil.png",
			payload:  []byte("<html><script>alert(1)</script></html>"),
		},
		{
			name:     "svg spoofed as png",
			filename: "evil.png",
			payload:  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &FileUsecase{}
			fh := buildTestMultipartHeader(t, tc.filename, tc.payload)
			key, err := u.UploadImageFile(context.Background(), "kb", fh)
			if err == nil || !strings.Contains(err.Error(), "unsupported image content type") {
				t.Fatalf("expected unsupported image content type error, got key=%q err=%v", key, err)
			}
			if key != "" {
				t.Fatalf("rejected upload returned key %q", key)
			}
		})
	}
}
