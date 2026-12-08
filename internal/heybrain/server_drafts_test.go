package heybrain

import "testing"

func TestExtractDraftAttachments(t *testing.T) {
	raw := `<div>Hi Peter and Andy,<br>Attached is the certificate.</div><br><action-text-attachment sgid="BAh7CEkiCGdpZAY=" content-type="application/pdf" filename="Officers Certificate (signed).pdf" filesize="42100"></action-text-attachment>`
	clean, atts := extractDraftAttachments(raw)
	if len(atts) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(atts))
	}
	if atts[0].Filename != "Officers Certificate (signed).pdf" {
		t.Fatalf("filename = %q", atts[0].Filename)
	}
	if atts[0].ContentType != "application/pdf" || atts[0].ByteSize != 42100 {
		t.Fatalf("unexpected attachment metadata: %+v", atts[0])
	}
	if clean != `<div>Hi Peter and Andy,<br>Attached is the certificate.</div><br>` {
		t.Fatalf("unexpected clean HTML: %q", clean)
	}
}
