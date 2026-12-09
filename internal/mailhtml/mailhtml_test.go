package mailhtml

import (
	"testing"
)

func TestExtractAttachmentsDeduplicationAndCategories(t *testing.T) {
	html := `<figure data-trix-attachment='{"sgid":"s1","url":"/rails/active_storage/blobs/a.pdf","filename":"report.pdf","contentType":"application/pdf","filesize":2048}'></figure>` +
		`<action-text-attachment sgid="s1" url="/rails/active_storage/blobs/a.pdf" filename="report.pdf" content-type="application/pdf" filesize="2048"></action-text-attachment>` +
		`<action-text-attachment sgid="s2" url="/rails/active_storage/blobs/b.zip" filename="bundle.zip" content-type="application/zip" filesize="512"></action-text-attachment>` +
		`<action-text-attachment sgid="s3" url="/rails/active_storage/blobs/c.png" filename="shot.png" content-type="image/png" filesize="1024"></action-text-attachment>` +
		`<action-text-attachment sgid="s4" url="/rails/active_storage/blobs/d.docx" filename="spec.docx" content-type="application/vnd.openxmlformats-officedocument.wordprocessingml.document" filesize="3072"></action-text-attachment>`

	atts := ExtractAttachments(88, html)
	if len(atts) != 4 {
		t.Fatalf("len(atts) = %d, want 4 (deduped): %+v", len(atts), atts)
	}
	if atts[0].ID != "88:1" || atts[0].Category != "pdf" || atts[0].HumanSize != "2.0 KB" {
		t.Errorf("att[0] = %+v", atts[0])
	}
	if atts[1].ID != "88:2" || atts[1].Category != "archive" || atts[1].HumanSize != "512 B" {
		t.Errorf("att[1] = %+v", atts[1])
	}
	if atts[2].ID != "88:3" || atts[2].Category != "image" {
		t.Errorf("att[2] = %+v", atts[2])
	}
	if atts[3].ID != "88:4" || atts[3].Category != "doc" {
		t.Errorf("att[3] = %+v", atts[3])
	}
}
