package htmlutil

import (
	"slices"
	"testing"
)

// The forward prefill HEY serves (entries/forwards/_body plus Entry::Forwardable): the
// forwarded header, the original's body in a blockquote, then the original's stored files
// as Trix figures carrying their sgid. Entities are as HEY escapes the attachment JSON.
const (
	forwardHeader = `<div>---------- Forwarded message ---------</div><div>From: Marcus Ortiz &lt;marcus@example.com&gt;</div><div><br></div>`
	forwardQuote  = `<blockquote><div>The revised floor plan is attached, along with the site photo.</div></blockquote>`

	floorPlanFigure = `<figure data-trix-attachment="{&quot;contentType&quot;:&quot;application/pdf&quot;,&quot;filename&quot;:&quot;Floor plan.pdf&quot;,&quot;filesize&quot;:48213,&quot;sgid&quot;:&quot;BAh7CEkiCGdpZAY6BkVU--floorplan&quot;,&quot;url&quot;:&quot;https://app.hey.com/rails/active_storage/blobs/redirect/floorplan/Floor%20plan.pdf&quot;}" data-trix-attributes="{&quot;presentation&quot;:&quot;gallery&quot;}"><figcaption class="attachment__caption"><span class="attachment__name">Floor plan.pdf</span></figcaption></figure>`
	sitePhotoFigure = `<figure data-trix-attachment="{&quot;contentType&quot;:&quot;image/jpeg&quot;,&quot;filename&quot;:&quot;site.jpg&quot;,&quot;filesize&quot;:913004,&quot;height&quot;:1200,&quot;sgid&quot;:&quot;BAh7CEkiCGdpZAY6BkVU--site&quot;,&quot;url&quot;:&quot;https://app.hey.com/rails/active_storage/blobs/redirect/site/site.jpg&quot;,&quot;width&quot;:1600}" data-trix-content-type="image/jpeg"><img src="https://app.hey.com/rails/active_storage/representations/site/site.jpg" width="1600" height="1200"><figcaption class="attachment__caption"></figcaption></figure>`

	// An inbound HTML email's body: a text/html attachment with no filename. It carries an
	// sgid here on purpose — the worst case, since the prefill moves sgid attachments out
	// of the blockquote — and it is still the message, not a file.
	embeddedBodyFigure = `<figure data-trix-attachment="{&quot;contentType&quot;:&quot;text/html&quot;,&quot;content&quot;:&quot;&lt;p&gt;Hello &lt;figure data-trix-attachment=\&quot;x\&quot;&gt;&lt;/figure&gt;&lt;/p&gt;&quot;,&quot;sgid&quot;:&quot;BAh7CEkiCGdpZAY6BkVU--body&quot;}" data-trix-content-type="text/html"></figure>`
)

func TestFileAttachmentNamesListsTheFilesAForwardCarries(t *testing.T) {
	content := forwardHeader + forwardQuote + floorPlanFigure + sitePhotoFigure

	if got, want := FileAttachmentNames(content), []string{"Floor plan.pdf", "site.jpg"}; !slices.Equal(got, want) {
		t.Errorf("names = %q, want %q", got, want)
	}
}

func TestWithoutFileAttachmentsDropsTheFilesAndKeepsTheMessage(t *testing.T) {
	content := forwardHeader + forwardQuote + floorPlanFigure + "\n" + sitePhotoFigure

	got, removed := WithoutFileAttachments(content)

	if want := forwardHeader + forwardQuote + "\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if want := []string{"Floor plan.pdf", "site.jpg"}; !slices.Equal(removed, want) {
		t.Errorf("removed = %q, want %q", removed, want)
	}
}

func TestWithoutFileAttachmentsLeavesContentWithNoFilesByteForByte(t *testing.T) {
	// Markup a parse and render would rewrite: an unclosed <br>, entities, attribute
	// quoting, a figure with no sgid (a remote image HEY did not store).
	content := forwardHeader + `<blockquote><div>Tea &amp; biscuits<br>at four</div><figure data-trix-attachment='{"url":"https://images.example.com/map.png","filename":"map.png"}'></figure></blockquote>` + embeddedBodyFigure

	got, removed := WithoutFileAttachments(content)

	if got != content {
		t.Errorf("content changed:\n got %q\nwant %q", got, content)
	}
	if len(removed) != 0 {
		t.Errorf("removed = %q, want nothing", removed)
	}
}

func TestWithoutFileAttachmentsKeepsAnEmbeddedHTMLBody(t *testing.T) {
	content := forwardHeader + `<blockquote></blockquote>` + embeddedBodyFigure + floorPlanFigure

	got, removed := WithoutFileAttachments(content)

	if want := forwardHeader + `<blockquote></blockquote>` + embeddedBodyFigure; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if want := []string{"Floor plan.pdf"}; !slices.Equal(removed, want) {
		t.Errorf("removed = %q, want %q", removed, want)
	}
}

func TestWithoutFileAttachmentsDropsAFileWhereverItSits(t *testing.T) {
	// HEY moves only the original's top-level files out of the quote; one nested deeper
	// stays inside it, and HEY attaches it all the same.
	content := `<blockquote><div>See below.` + floorPlanFigure + `</div></blockquote>`

	got, removed := WithoutFileAttachments(content)

	if want := `<blockquote><div>See below.</div></blockquote>`; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if want := []string{"Floor plan.pdf"}; !slices.Equal(removed, want) {
		t.Errorf("removed = %q, want %q", removed, want)
	}
}

func TestWithoutFileAttachmentsDropsActionTextAttachments(t *testing.T) {
	content := `<div>Contract below</div>` +
		`<action-text-attachment sgid="BAh7CEkiCGdpZAY6BkVU--contract" content-type="application/pdf" filename="Contract.pdf" filesize="1024" url="https://app.hey.com/rails/active_storage/blobs/redirect/contract/Contract.pdf"><figure class="attachment"><figcaption>Contract.pdf</figcaption></figure></action-text-attachment>` +
		`<action-text-attachment sgid="BAh7CEkiCGdpZAY6BkVU--body" content-type="text/html" content="&lt;p&gt;Hello&lt;/p&gt;"></action-text-attachment>`

	got, removed := WithoutFileAttachments(content)

	if want := `<div>Contract below</div><action-text-attachment sgid="BAh7CEkiCGdpZAY6BkVU--body" content-type="text/html" content="&lt;p&gt;Hello&lt;/p&gt;"></action-text-attachment>`; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if want := []string{"Contract.pdf"}; !slices.Equal(removed, want) {
		t.Errorf("removed = %q, want %q", removed, want)
	}
}

func TestWithoutFileAttachmentsHandlesAFigureInsideAFigure(t *testing.T) {
	content := `<p>Before</p>` + `<figure data-trix-attachment="{&quot;filename&quot;:&quot;a.pdf&quot;,&quot;sgid&quot;:&quot;s1&quot;}"><figure><figcaption>a.pdf</figcaption></figure><span>still a.pdf</span></figure>` + `<p>After</p>`

	got, _ := WithoutFileAttachments(content)

	if want := `<p>Before</p><p>After</p>`; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

// A file HEY stored without a name — a MIME part that gave none — still goes with the
// forward, so it is listed (by its empty name) and dropped. Only text/html with no
// filename is the message's body.
func TestWithoutFileAttachmentsDropsAFileWithNoName(t *testing.T) {
	unnamed := `<figure data-trix-attachment="{&quot;contentType&quot;:&quot;application/pdf&quot;,&quot;sgid&quot;:&quot;BAh7CEkiCGdpZAY6BkVU--unnamed&quot;}"></figure>`
	unnamedTag := `<action-text-attachment sgid="BAh7CEkiCGdpZAY6BkVU--unnamed2" content-type="application/octet-stream"></action-text-attachment>`
	content := forwardQuote + embeddedBodyFigure + unnamed + unnamedTag

	if got, want := FileAttachmentNames(content), []string{"", ""}; !slices.Equal(got, want) {
		t.Errorf("names = %q, want %q", got, want)
	}
	got, _ := WithoutFileAttachments(content)
	if want := forwardQuote + embeddedBodyFigure; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}
