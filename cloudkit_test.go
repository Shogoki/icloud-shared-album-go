package icloudalbum

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

const testShortGUID = "08cAbCdEfGhIjKlMnOp-QrS_t"

func TestIsShortGUID(t *testing.T) {
	tests := []struct {
		token string
		want  bool
	}{
		{"0aZ9_xY8-wV7uT6sR5qP4oN3m", true},
		{testShortGUID, true},
		// Legacy sharedstreams tokens must keep taking the old path.
		{"B2R5MbK9V8BScyX", false},
		{"B2R5MbK9V8BScyX;extra", false},
		{"A5abcdef", false},
		{"08cAbCdEfGhIjKlMnOp-QrS_", false},  // one short
		{"08cAbCdEfGhIjKlMnOp+QrS_t", false}, // not URL-safe base64
		{"", false},
	}
	for _, tt := range tests {
		if got := isShortGUID(tt.token); got != tt.want {
			t.Errorf("isShortGUID(%q) = %v, want %v", tt.token, got, tt.want)
		}
	}
}

func TestTokenFromURL(t *testing.T) {
	tests := []struct {
		link string
		want string
	}{
		{"https://photos.icloud.com/shared/album/08cAbCdEfGhIjKlMnOp-QrS_t", "08cAbCdEfGhIjKlMnOp-QrS_t"},
		{"https://photos.icloud.com/shared/album/08cAbCdEfGhIjKlMnOp-QrS_t/", "08cAbCdEfGhIjKlMnOp-QrS_t"},
		{"https://photos.icloud.com/shared/album/08cAbCdEfGhIjKlMnOp-QrS_t?ref=x", "08cAbCdEfGhIjKlMnOp-QrS_t"},
		{" https://www.icloud.com/sharedalbum/#B2R5MbK9V8BScyX\n", "B2R5MbK9V8BScyX"},
		{"https://www.icloud.com/sharedalbum/#B2R5MbK9V8BScyX;extra", "B2R5MbK9V8BScyX;extra"},
		{"https://www.icloud.com/sharedalbum/de-de/#B2R5MbK9V8BScyX", "B2R5MbK9V8BScyX"},
		// Bare tokens and unrecognised links pass through untouched.
		{"B2R5MbK9V8BScyX", "B2R5MbK9V8BScyX"},
		{"08cAbCdEfGhIjKlMnOp-QrS_t", "08cAbCdEfGhIjKlMnOp-QrS_t"},
		{"https://example.com/somewhere", "https://example.com/somewhere"},
	}
	for _, tt := range tests {
		if got := TokenFromURL(tt.link); got != tt.want {
			t.Errorf("TokenFromURL(%q) = %q, want %q", tt.link, got, tt.want)
		}
	}
}

// fakeCloudKit serves the recorded resolve and query responses in testdata and
// records what the client sent.
type fakeCloudKit struct {
	t       *testing.T
	server  *httptest.Server
	queries []map[string]any
	tokens  []string
}

func newFakeCloudKit(t *testing.T) *fakeCloudKit {
	f := &fakeCloudKit{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeCloudKit) client() *Client {
	c := NewClient()
	c.cloudKitBase = f.server.URL
	return c
}

func (f *fakeCloudKit) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		f.t.Errorf("request body is not JSON: %s", body)
	}

	switch r.URL.Path {
	case "/database/1/com.apple.photos.cloud/production/public/records/resolve":
		want := `{"shortGUIDs":[{"value":"` + testShortGUID + `"}]}`
		if string(body) != want {
			f.t.Errorf("resolve body = %s, want %s", body, want)
		}
		f.serveFixture(w, "cloudkit_resolve.json")

	case "/database/1/com.apple.photos.cloud/production/shared/records/query":
		f.queries = append(f.queries, payload)
		f.tokens = append(f.tokens, r.URL.Query().Get("publicAccessAuthToken"))
		if payload["continuationMarker"] == "page-2-marker" {
			f.serveFixture(w, "cloudkit_query_page2.json")
		} else {
			f.serveFixture(w, "cloudkit_query_page1.json")
		}

	default:
		f.t.Errorf("unexpected request to %s", r.URL.Path)
		http.NotFound(w, r)
	}
}

func (f *fakeCloudKit) serveFixture(w http.ResponseWriter, name string) {
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		f.t.Fatal(err)
	}
	w.Write([]byte(strings.ReplaceAll(string(b), "{{SERVER}}", f.server.URL)))
}

func TestGetImagesCloudKit(t *testing.T) {
	fake := newFakeCloudKit(t)
	resp, err := fake.client().GetImages(testShortGUID)
	if err != nil {
		t.Fatalf("GetImages: %v", err)
	}

	t.Run("pages through the album with the anonymous token", func(t *testing.T) {
		if len(fake.queries) != 2 {
			t.Fatalf("made %d queries, want 2", len(fake.queries))
		}
		if _, ok := fake.queries[0]["continuationMarker"]; ok {
			t.Error("first query sent a continuation marker")
		}
		for i, token := range fake.tokens {
			if token != "anon-token" {
				t.Errorf("query %d used token %q, want the one from resolve", i, token)
			}
		}
		zone, _ := fake.queries[0]["zoneID"].(map[string]any)
		if zone["zoneName"] != "SharedCollection-00000000-0000-0000-0000-000000000001" || zone["ownerRecordName"] != "_owner" {
			t.Errorf("query zoneID = %v, want the resolved zone", zone)
		}
	})

	t.Run("metadata", func(t *testing.T) {
		m := resp.Metadata
		if m.StreamName != "Summer Trip" || m.UserFirstName != "Jane" || m.UserLastName != "Doe" {
			t.Errorf("metadata = %+v", m)
		}
		if m.ItemsReturned != 4 {
			t.Errorf("ItemsReturned = %d, want 4", m.ItemsReturned)
		}
	})

	// The orphaned asset, whose master is missing, is dropped; the rest keep
	// the order the query returned them in.
	var guids []string
	for _, p := range resp.Photos {
		guids = append(guids, p.PhotoGUID)
	}
	if got, want := strings.Join(guids, ","), "ASSET-LIVE,ASSET-EDITED,ASSET-VIDEO,ASSET-JPEG"; got != want {
		t.Fatalf("photos = %s, want %s", got, want)
	}
	live, edited, video, jpeg := resp.Photos[0], resp.Photos[1], resp.Photos[2], resp.Photos[3]

	t.Run("live photo shows as a still, without HEIC or motion", func(t *testing.T) {
		assertDerivativeKeys(t, live, "JPEGMed", "JPEGThumb")
		if live.MediaAssetType != nil {
			t.Errorf("MediaAssetType = %q, want nil for a photo", *live.MediaAssetType)
		}
		if live.Width != 1536 || live.Height != 2048 {
			t.Errorf("size = %dx%d, want that of JPEGMed", live.Width, live.Height)
		}
		if live.Caption != "Sunset over the bay" {
			t.Errorf("Caption = %q", live.Caption)
		}
		if live.BatchGUID != "BATCH-1" {
			t.Errorf("BatchGUID = %q", live.BatchGUID)
		}
		if want := time.UnixMilli(1795649696580).UTC(); !live.DateCreated.Equal(want) {
			t.Errorf("DateCreated = %v, want %v", live.DateCreated, want)
		}
		if want := time.UnixMilli(1796132904909).UTC(); !live.BatchDateCreated.Equal(want) {
			t.Errorf("BatchDateCreated = %v, want %v", live.BatchDateCreated, want)
		}

		med := live.Derivatives["JPEGMed"]
		if med.Checksum != "med-live" || med.FileSize != 811155 || med.Width != 1536 || med.Height != 2048 {
			t.Errorf("JPEGMed = %+v", med)
		}
		// The CDN serves the Content-Type the file name implies, so a JPEG
		// derivative of IMG_0001.HEIC must be named .jpg.
		if med.URL == nil || *med.URL != "https://cvws.example/B/med-live/IMG_0001.jpg?e=1" {
			t.Errorf("JPEGMed URL = %v", derefString(med.URL))
		}
	})

	t.Run("edited photo uses the asset's resources, not the master's", func(t *testing.T) {
		// JPEGFull is HEIC here despite its name, so it is left out.
		assertDerivativeKeys(t, edited, "JPEGMed", "JPEGThumb")
		if got := edited.Derivatives["JPEGMed"].Checksum; got != "med-edited" {
			t.Errorf("JPEGMed checksum = %q, want the edited one", got)
		}
		if edited.Width != 2048 || edited.Height != 1536 {
			t.Errorf("size = %dx%d, want the edited 2048x1536", edited.Width, edited.Height)
		}
	})

	t.Run("video", func(t *testing.T) {
		assertDerivativeKeys(t, video, "JPEGThumb", "VidMed", "VidSmall")
		if video.MediaAssetType == nil || *video.MediaAssetType != "video" {
			t.Errorf("MediaAssetType = %v, want video", video.MediaAssetType)
		}
		if video.Width != 1280 || video.Height != 720 {
			t.Errorf("size = %dx%d, want that of VidMed", video.Width, video.Height)
		}
		if got := derefString(video.Derivatives["VidMed"].URL); got != "https://cvws.example/B/vidmed-video/IMG_0003.mp4?e=1" {
			t.Errorf("VidMed URL = %s", got)
		}
		if got := derefString(video.Derivatives["VidSmall"].URL); got != "https://cvws.example/B/vidsmall-video/IMG_0003.mov?e=1" {
			t.Errorf("VidSmall URL = %s", got)
		}
	})

	t.Run("JPEG original is kept", func(t *testing.T) {
		assertDerivativeKeys(t, jpeg, "JPEGThumb", "Original")
		if jpeg.Width != 4032 || jpeg.Height != 3024 {
			t.Errorf("size = %dx%d, want the original's", jpeg.Width, jpeg.Height)
		}
		// No filenameEnc on the master: a generic name still gets the
		// right extension.
		if got := derefString(jpeg.Derivatives["Original"].URL); got != "https://cvws.example/B/orig-jpeg/photo.jpg?e=1" {
			t.Errorf("Original URL = %s", got)
		}
	})
}

func TestGetImagesCloudKitResolveFailure(t *testing.T) {
	tests := []struct {
		name    string
		reply   string
		wantErr string
	}{
		{
			name:    "unknown album",
			reply:   `{"results":[{"shortGUID":{"value":"x"},"reason":"Cannot resolve shortGUID","serverErrorCode":"NOT_FOUND"}]}`,
			wantErr: "NOT_FOUND: Cannot resolve shortGUID",
		},
		{
			name:    "album without public access",
			reply:   `{"results":[{"zoneID":{"zoneName":"z"},"requireAppleLogin":true}]}`,
			wantErr: "does not allow anonymous access",
		},
		{
			name:    "no result",
			reply:   `{"results":[]}`,
			wantErr: "expected 1 result, got 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(tt.reply))
			}))
			defer server.Close()

			c := NewClient()
			c.cloudKitBase = server.URL
			_, err := c.GetImages(testShortGUID)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("GetImages error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// An expired or rejected token must surface CloudKit's reason, and the error
// must not leak the token, which rides in the query string.
func TestGetImagesCloudKitQueryFailure(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/records/resolve") {
			w.Write([]byte(`{"results":[{"zoneID":{"zoneName":"z","ownerRecordName":"o"},` +
				`"anonymousPublicAccess":{"token":"secret-token","databasePartition":"` + server.URL + `"}}]}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"serverErrorCode":"AUTHENTICATION_FAILED","reason":"failed to construct encrypted token wrapper"}`))
	}))
	defer server.Close()

	c := NewClient()
	c.cloudKitBase = server.URL
	_, err := c.GetImages(testShortGUID)
	if err == nil {
		t.Fatal("GetImages succeeded against a rejecting server")
	}
	if !strings.Contains(err.Error(), "AUTHENTICATION_FAILED") {
		t.Errorf("error = %v, want CloudKit's error code in it", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error leaks the access token: %v", err)
	}
}

func TestGetImagesCloudKitTransportErrorHidesToken(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Point the query at a port nothing listens on.
		w.Write([]byte(`{"results":[{"zoneID":{"zoneName":"z"},` +
			`"anonymousPublicAccess":{"token":"secret-token","databasePartition":"http://127.0.0.1:1"}}]}`))
	}))
	defer server.Close()

	c := NewClient()
	c.cloudKitBase = server.URL
	_, err := c.GetImages(testShortGUID)
	if err == nil {
		t.Fatal("GetImages succeeded with an unreachable partition")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error leaks the access token: %v", err)
	}
}

func assertDerivativeKeys(t *testing.T, img Image, want ...string) {
	t.Helper()
	got := make([]string, 0, len(img.Derivatives))
	for key := range img.Derivatives {
		got = append(got, key)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s derivatives = %v, want %v", img.PhotoGUID, got, want)
	}
}

func derefString(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}
