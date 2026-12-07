package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"
	"time"

	icloudalbum "github.com/Shogoki/icloud-shared-album-go"
	"github.com/gorilla/mux"
)

// ImageResponse is one photo as the album endpoint reports it.
//
// PhotoGUID, the dimensions and AssetType exist so a static site generator can
// build markup ahead of time: the GUID addresses the image proxy, whose URLs do
// not expire, and the dimensions let a page reserve the right box before the
// image arrives. Small*/Medium* are the dimensions the proxy's resized
// "small" and "medium" sizes come out at, so a page can size them without
// fetching them. FullImageURL and ThumbnailURL remain the signed iCloud URLs
// and stop working minutes after this response is produced — twenty minutes
// after iCloud issued them, as observed.
type ImageResponse struct {
	PhotoGUID    string `json:"photoGuid"`
	Caption      string `json:"caption"`
	FullImageURL string `json:"fullImageUrl"`
	ThumbnailURL string `json:"thumbnailUrl"`
	AssetType    string `json:"assetType"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	ThumbWidth   int    `json:"thumbWidth"`
	ThumbHeight  int    `json:"thumbHeight"`
	SmallWidth   int    `json:"smallWidth"`
	SmallHeight  int    `json:"smallHeight"`
	MediumWidth  int    `json:"mediumWidth"`
	MediumHeight int    `json:"mediumHeight"`
}

// ErrorResponse represents error response structure
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// pickDerivatives returns a photo's smallest and largest derivative. Legacy
// albums ship two per photo, keyed by size — a 342px preview and a 2048px
// rendition. CloudKit albums (photos.icloud.com/shared/album links) key them
// by resource name — a 360×480 JPEGThumb and a 2048px JPEGMed for a typical
// photo, plus video renditions for a video. Neither set is guaranteed, so
// both are chosen by file size rather than by key.
//
// Keys are visited in sorted order so that equal file sizes resolve the same
// way on every call. Map iteration order would otherwise make the choice, and
// with it the proxy's ETag, vary between requests.
func pickDerivatives(photo icloudalbum.Image) (thumb, full icloudalbum.Derivative, ok bool) {
	keys := make([]string, 0, len(photo.Derivatives))
	for key := range photo.Derivatives {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for i, key := range keys {
		d := photo.Derivatives[key]
		if i == 0 {
			thumb, full = d, d
			continue
		}
		if d.FileSize < thumb.FileSize {
			thumb = d
		}
		if d.FileSize > full.FileSize {
			full = d
		}
	}
	return thumb, full, len(keys) > 0
}

// sortPhotos orders photos oldest first, the order an album reads in.
//
// The GUID tiebreak keeps the result stable for photos sharing a timestamp,
// which matters because a build step turns this order into committed markup;
// without it, identical data would produce a different file on every run.
func sortPhotos(photos []icloudalbum.Image) []icloudalbum.Image {
	sorted := make([]icloudalbum.Image, len(photos))
	copy(sorted, photos)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].DateCreated.Equal(sorted[j].DateCreated) {
			return sorted[i].DateCreated.Before(sorted[j].DateCreated)
		}
		return sorted[i].PhotoGUID < sorted[j].PhotoGUID
	})
	return sorted
}

// toImageResponses maps resolved photos into the wire format, oldest first.
func toImageResponses(photos []icloudalbum.Image) []ImageResponse {
	sorted := sortPhotos(photos)
	out := make([]ImageResponse, 0, len(sorted))

	for _, photo := range sorted {
		thumb, full, ok := pickDerivatives(photo)
		if !ok {
			// No derivative means nothing to show; skip rather than emit an
			// entry whose URLs are both empty.
			continue
		}

		assetType := "image"
		if photo.MediaAssetType != nil && *photo.MediaAssetType == "video" {
			assetType = "video"
		}

		smallWidth, smallHeight := scaledSize(full.Width, full.Height, resizedSizes[sizeSmall])
		mediumWidth, mediumHeight := scaledSize(full.Width, full.Height, resizedSizes[sizeMedium])
		out = append(out, ImageResponse{
			PhotoGUID:    photo.PhotoGUID,
			Caption:      photo.Caption,
			FullImageURL: derefURL(full.URL),
			ThumbnailURL: derefURL(thumb.URL),
			AssetType:    assetType,
			Width:        full.Width,
			Height:       full.Height,
			ThumbWidth:   thumb.Width,
			ThumbHeight:  thumb.Height,
			SmallWidth:   smallWidth,
			SmallHeight:  smallHeight,
			MediumWidth:  mediumWidth,
			MediumHeight: mediumHeight,
		})
	}

	return out
}

func derefURL(u *string) string {
	if u == nil {
		return ""
	}
	return *u
}

func (s *server) getAlbumHandler(w http.ResponseWriter, r *http.Request) {
	key := mux.Vars(r)["key"]
	if key == "" {
		sendError(w, http.StatusBadRequest, "Missing album key", "Album key is required")
		return
	}

	response, err := s.albums.get(key)
	if err != nil {
		log.Printf("album %s: %v", key, err)
		sendError(w, http.StatusInternalServerError, "Failed to fetch album", err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", albumCacheControl(response.Photos, time.Now()))
	if err := json.NewEncoder(w).Encode(toImageResponses(response.Photos)); err != nil {
		log.Printf("album %s: encoding response: %v", key, err)
	}
}

// albumMaxAge is how long the album endpoint's response may be cached when
// nothing shorter is called for.
const albumMaxAge = 15 * time.Minute

// albumCacheControl lets a cache keep the album response for albumMaxAge, but
// no longer than its signed URLs have left before urlExpiryMargin: a copy used
// at the end of its max-age still lists URLs with that much life in them.
func albumCacheControl(photos []icloudalbum.Image, now time.Time) string {
	maxAge := albumMaxAge
	if urlsExpire, ok := urlExpiry(photos); ok {
		maxAge = min(maxAge, max(0, urlsExpire.Sub(now)-urlExpiryMargin))
	}
	return "public, max-age=" + strconv.Itoa(int(maxAge/time.Second))
}

// errorCacheControl keeps every error response out of every cache. An error
// describes one moment — iCloud was slow, an album came back half resolved —
// and a cache that keeps it turns a blip into a broken image for hours. Leaving
// the header off is not enough: a CDN fills in its own default, and Cloudflare's
// is max-age=14400, which is how a 404 for a photo that exists stayed on a
// reader's phone.
const errorCacheControl = "no-store"

func sendError(w http.ResponseWriter, statusCode int, error string, message string) {
	// The image proxy sets its long-lived cache headers and ETag before it
	// knows whether the fetch will succeed; none of that may go out on an
	// error sent in the image's place.
	w.Header().Del("ETag")
	w.Header().Set("Cache-Control", errorCacheControl)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(ErrorResponse{Error: error, Message: message})
}
