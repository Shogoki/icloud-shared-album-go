package icloudalbum

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// Shared albums created by recent versions of the Photos app are not served by the
// sharedstreams service at all. Their links look like
//
//	https://photos.icloud.com/shared/album/08cAbCdEfGhIjKlMnOp-QrS_t
//
// and the last path segment is a CloudKit "shortGUID". The album is a
// SharedCollection zone in the com.apple.photos.cloud container, readable
// without an Apple ID once the shortGUID has been resolved:
//
//  1. records/resolve on the public database turns the shortGUID into the
//     album's zone, its title and owner, and an anonymous access token bound
//     to one database partition (p71-ckdatabasews.icloud.com and the like).
//  2. records/query on that partition's shared database lists the album as
//     CPLAsset/CPLMaster record pairs — the same schema iCloud Photos uses.
//  3. Every resource field on those records already carries a signed
//     downloadURL, so there is no equivalent of webasseturls.

const (
	cloudKitBaseURL   = "https://ckdatabasews.icloud.com"
	cloudKitContainer = "com.apple.photos.cloud"

	// The query the Photos web app uses to list an album oldest first. It
	// returns each CPLAsset together with the CPLMaster it points at.
	cloudKitAlbumQuery = "CPLAssetAndMasterByAssetDateWithoutHiddenOrDeleted"

	// Records per query page. The two record types count separately, so a
	// page holds about half this many photos.
	cloudKitPageSize = 200

	// An album large enough to need more pages than this is far beyond what
	// a shared album can hold, so hitting the limit means the server keeps
	// handing back the same marker.
	cloudKitMaxPages = 100
)

// shortGUIDLength is the length of every CloudKit shortGUID seen in a shared
// album link. Legacy sharedstreams tokens are 15 characters, so length alone
// tells the two apart.
const shortGUIDLength = 25

// isShortGUID reports whether token is a CloudKit shortGUID rather than a
// legacy sharedstreams token. ShortGUIDs use the URL-safe base64 alphabet.
func isShortGUID(token string) bool {
	if len(token) != shortGUIDLength {
		return false
	}
	for i := 0; i < len(token); i++ {
		ch := token[i]
		if !('a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || '0' <= ch && ch <= '9' || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// TokenFromURL extracts the album token from a shared album link. It accepts
// both the legacy form (https://www.icloud.com/sharedalbum/#B0z5qAGN1JIFd3y)
// and the CloudKit form (https://photos.icloud.com/shared/album/<shortGUID>).
// Anything else, including a bare token, is returned unchanged.
func TokenFromURL(link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Host == "" {
		return link
	}
	if strings.Contains(u.Path, "/sharedalbum") && u.Fragment != "" {
		return u.Fragment
	}
	if rest, ok := strings.CutPrefix(u.Path, "/shared/album/"); ok {
		if token, _, _ := strings.Cut(rest, "/"); token != "" {
			return token
		}
	}
	return link
}

func (c *Client) cloudKitURL() string {
	if c.cloudKitBase != "" {
		return c.cloudKitBase
	}
	return cloudKitBaseURL
}

// ckZoneID identifies the album's zone. It is passed back verbatim in queries.
type ckZoneID struct {
	ZoneName        string `json:"zoneName"`
	OwnerRecordName string `json:"ownerRecordName"`
	ZoneType        string `json:"zoneType,omitempty"`
}

type ckField struct {
	Value json.RawMessage `json:"value"`
	Type  string          `json:"type"`
}

type ckFields map[string]ckField

type ckRecord struct {
	RecordName string   `json:"recordName"`
	RecordType string   `json:"recordType"`
	Fields     ckFields `json:"fields"`
}

// ckError is CloudKit's error shape, both for a failed request and for a
// failed item inside an otherwise successful one.
type ckError struct {
	ServerErrorCode string `json:"serverErrorCode"`
	Reason          string `json:"reason"`
}

type ckResolveResponse struct {
	Results []struct {
		ckError
		ZoneID ckZoneID `json:"zoneID"`
		Share  struct {
			Fields ckFields `json:"fields"`
		} `json:"share"`
		OwnerIdentity struct {
			NameComponents struct {
				GivenName  string `json:"givenName"`
				FamilyName string `json:"familyName"`
			} `json:"nameComponents"`
		} `json:"ownerIdentity"`
		AnonymousPublicAccess *struct {
			Token             string `json:"token"`
			DatabasePartition string `json:"databasePartition"`
		} `json:"anonymousPublicAccess"`
	} `json:"results"`
}

type ckQueryResponse struct {
	Records            []ckRecord `json:"records"`
	ContinuationMarker string     `json:"continuationMarker"`
}

// ckAsset is the value of a resource field such as resJPEGMedRes.
type ckAsset struct {
	FileChecksum string `json:"fileChecksum"`
	Size         int64  `json:"size"`
	DownloadURL  string `json:"downloadURL"`
}

func (f ckFields) str(name string) string {
	var s string
	if field, ok := f[name]; ok {
		_ = json.Unmarshal(field.Value, &s)
	}
	return s
}

func (f ckFields) num(name string) int64 {
	var n int64
	if field, ok := f[name]; ok {
		_ = json.Unmarshal(field.Value, &n)
	}
	return n
}

// timestamp reads a TIMESTAMP field, which CloudKit sends as milliseconds.
func (f ckFields) timestamp(name string) time.Time {
	ms := f.num(name)
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// decoded reads an ENCRYPTED_BYTES field. For a public album the server has
// already decrypted it; what remains is base64.
func (f ckFields) decoded(name string) string {
	b, err := base64.StdEncoding.DecodeString(f.str(name))
	if err != nil {
		return ""
	}
	return string(b)
}

func (f ckFields) asset(name string) (ckAsset, bool) {
	var a ckAsset
	field, ok := f[name]
	if !ok || json.Unmarshal(field.Value, &a) != nil || a.DownloadURL == "" {
		return ckAsset{}, false
	}
	return a, true
}

// hasResources reports whether a record carries any resource fields. A
// CPLAsset only does when the photo was edited, and then its resources — not
// the master's — are what the owner wants shown.
func (f ckFields) hasResources() bool {
	for name := range f {
		if strings.HasPrefix(name, "res") && strings.HasSuffix(name, "Res") {
			return true
		}
	}
	return false
}

// Which resources become derivatives, by the name between "res" and "Res".
//
// Only formats a browser can show are exposed. A photo's original is usually
// HEIC, and an edited photo's JPEGFull can be too despite the name, so every
// resource is also checked against its own file type. The video part of a
// Live Photo is left out, as the legacy service did: the album shows it as a
// still.
var (
	photoResources = []string{"JPEGThumb", "JPEGMed", "JPEGLarge", "JPEGFull", "Original"}
	videoResources = []string{"JPEGThumb", "VidSmall", "VidMed", "VidFull"}

	// File extensions by uniform type identifier. The asset CDN derives the
	// Content-Type it serves from the file name in the URL, so the name has
	// to carry the right extension.
	webFileTypes = map[string]string{
		"public.jpeg":               ".jpg",
		"public.png":                ".png",
		"com.apple.quicktime-movie": ".mov",
		"public.mpeg-4":             ".mp4",
	}
)

// GetImages for an album whose token is a CloudKit shortGUID.
func (c *Client) getCloudKitImages(shortGUID string) (*Response, error) {
	resolved, err := c.resolveShortGUID(shortGUID)
	if err != nil {
		return nil, fmt.Errorf("resolving album: %w", err)
	}
	result := resolved.Results[0]
	access := result.AnonymousPublicAccess
	c.logf("Resolved %s to zone %s on %s\n", shortGUID, result.ZoneID.ZoneName, access.DatabasePartition)

	records, err := c.queryAlbum(access.DatabasePartition, access.Token, result.ZoneID)
	if err != nil {
		return nil, fmt.Errorf("listing album: %w", err)
	}

	photos := cloudKitImages(records)
	c.logf("Got %d photos from %d records\n", len(photos), len(records))

	owner := result.OwnerIdentity.NameComponents
	return &Response{
		Metadata: Metadata{
			StreamName:    result.Share.Fields.str("cloudkit.title"),
			UserFirstName: owner.GivenName,
			UserLastName:  owner.FamilyName,
			ItemsReturned: len(photos),
		},
		Photos: photos,
	}, nil
}

func (c *Client) resolveShortGUID(shortGUID string) (*ckResolveResponse, error) {
	endpoint := fmt.Sprintf("%s/database/1/%s/production/public/records/resolve?remapEnums=true",
		c.cloudKitURL(), cloudKitContainer)
	payload := map[string]any{"shortGUIDs": []map[string]string{{"value": shortGUID}}}

	var resp ckResolveResponse
	if err := c.postCloudKit(endpoint, payload, &resp); err != nil {
		return nil, err
	}
	if len(resp.Results) != 1 {
		return nil, fmt.Errorf("expected 1 result, got %d", len(resp.Results))
	}
	result := resp.Results[0]
	if result.ServerErrorCode != "" {
		return nil, fmt.Errorf("%s: %s", result.ServerErrorCode, result.Reason)
	}
	if result.AnonymousPublicAccess == nil || result.AnonymousPublicAccess.Token == "" {
		return nil, fmt.Errorf("album does not allow anonymous access")
	}
	return &resp, nil
}

// queryAlbum pages through every record in the album's zone.
func (c *Client) queryAlbum(partition, token string, zone ckZoneID) ([]ckRecord, error) {
	params := url.Values{"remapEnums": {"true"}, "publicAccessAuthToken": {token}}
	endpoint := fmt.Sprintf("%s/database/1/%s/production/shared/records/query?%s",
		strings.TrimSuffix(partition, "/"), cloudKitContainer, params.Encode())

	var records []ckRecord
	marker := ""
	for page := 0; page < cloudKitMaxPages; page++ {
		payload := map[string]any{
			"query": map[string]any{
				"recordType": cloudKitAlbumQuery,
				"filterBy": []map[string]any{{
					"fieldName":  "direction",
					"comparator": "EQUALS",
					"fieldValue": map[string]string{"value": "ASCENDING", "type": "STRING"},
				}},
			},
			"zoneID":       zone,
			"resultsLimit": cloudKitPageSize,
		}
		if marker != "" {
			payload["continuationMarker"] = marker
		}

		var resp ckQueryResponse
		if err := c.postCloudKit(endpoint, payload, &resp); err != nil {
			return nil, err
		}
		records = append(records, resp.Records...)
		c.logf("Query page %d: %d records\n", page, len(resp.Records))

		if resp.ContinuationMarker == "" || len(resp.Records) == 0 {
			return records, nil
		}
		marker = resp.ContinuationMarker
	}
	return nil, fmt.Errorf("album did not finish within %d pages", cloudKitMaxPages)
}

// postCloudKit sends one CloudKit web services request and decodes its JSON
// reply into out. The URL is not part of any error: it carries the access
// token.
func (c *Client) postCloudKit(endpoint string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling payload: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Origin", "https://www.icloud.com")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP request failed: %w", withoutURL(err))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response body: %w", err)
	}
	c.logf("CloudKit response %s: %s\n", resp.Status, respBody)

	if resp.StatusCode != http.StatusOK {
		var ckErr ckError
		if json.Unmarshal(respBody, &ckErr) == nil && ckErr.ServerErrorCode != "" {
			return fmt.Errorf("%s: %s: %s", resp.Status, ckErr.ServerErrorCode, ckErr.Reason)
		}
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("unmarshaling response: %w", err)
	}
	return nil
}

// withoutURL strips the request URL from a transport error, since the URL
// carries the anonymous access token.
func withoutURL(err error) error {
	if urlErr, ok := err.(*url.Error); ok {
		return urlErr.Err
	}
	return err
}

// cloudKitImages pairs every CPLAsset with its CPLMaster and converts the pair
// into an Image, keeping the order the query returned them in.
func cloudKitImages(records []ckRecord) []Image {
	masters := make(map[string]ckFields)
	for _, rec := range records {
		if rec.RecordType == "CPLMaster" {
			masters[rec.RecordName] = rec.Fields
		}
	}

	images := make([]Image, 0, len(records)/2)
	for _, rec := range records {
		if rec.RecordType != "CPLAsset" {
			continue
		}
		var ref struct {
			RecordName string `json:"recordName"`
		}
		if field, ok := rec.Fields["masterRef"]; ok {
			_ = json.Unmarshal(field.Value, &ref)
		}
		master, ok := masters[ref.RecordName]
		if !ok {
			continue
		}
		images = append(images, cloudKitImage(rec.RecordName, rec.Fields, master))
	}
	return images
}

func cloudKitImage(guid string, asset, master ckFields) Image {
	// The app treats anything with a duration as a video; a Live Photo has
	// none, its motion lives in separate resources.
	isVideo := asset.num("duration") > 0
	names := photoResources
	if isVideo {
		names = videoResources
	}

	resources := master
	if asset.hasResources() {
		resources = asset
	}

	stem := strings.TrimSuffix(master.decoded("filenameEnc"), path.Ext(master.decoded("filenameEnc")))
	if stem == "" {
		stem = "photo"
	}

	img := Image{
		BatchGUID:        asset.str("assetBatchId"),
		Derivatives:      make(map[string]Derivative),
		BatchDateCreated: asset.timestamp("addedDate"),
		DateCreated:      asset.timestamp("assetDate"),
		PhotoGUID:        guid,
		Caption:          asset.decoded("captionEnc"),
	}
	if isVideo {
		video := "video"
		img.MediaAssetType = &video
	}

	var largest int64 = -1
	for _, name := range names {
		a, ok := resources.asset("res" + name + "Res")
		if !ok {
			continue
		}
		ext, ok := webFileTypes[resources.str("res"+name+"FileType")]
		if !ok {
			continue
		}
		link := strings.ReplaceAll(a.DownloadURL, "${f}", url.PathEscape(stem+ext))
		d := Derivative{
			Checksum: a.FileChecksum,
			FileSize: a.Size,
			Width:    int(resources.num("res" + name + "Width")),
			Height:   int(resources.num("res" + name + "Height")),
			URL:      &link,
		}
		img.Derivatives[name] = d

		// The photo's own dimensions are those of its largest rendition,
		// which is the one shown full size.
		if d.FileSize > largest {
			largest = d.FileSize
			img.Width, img.Height = d.Width, d.Height
		}
	}
	return img
}
