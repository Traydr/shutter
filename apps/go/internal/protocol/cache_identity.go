package protocol

import "strconv"

// The names Shutter stores, caches, and tags one source's derived objects
// under. All of them derive from the source fingerprint, so no key or tag
// reveals a Source ID.

func cachePrefix(routeClass RouteClass, spaceID string, sourceHash string) string {
	return "cache/v1/" + string(routeClass) + "/" + EncodeURIComponent(spaceID) + "/" + sourceHash + "/"
}

func masterPrefix(spaceID string, sourceHash string) string {
	return "masters/v1/" + EncodeURIComponent(spaceID) + "/" + sourceHash + "/"
}

// MasterPreviewKey is the object key of a source's Master Preview of one kind.
func MasterPreviewKey(spaceID string, sourceID string, kind PreviewKind) string {
	return masterPrefix(spaceID, SourceFingerprint(spaceID, sourceID)) + string(kind) + ".webp"
}

// MasterPurgePrefix is the key prefix of every Master Preview of a source.
func MasterPurgePrefix(spaceID string, sourceID string) string {
	return masterPrefix(spaceID, SourceFingerprint(spaceID, sourceID))
}

// R2CachePurgePrefix is the key prefix of every cached Image Optimization of a source.
func R2CachePurgePrefix(routeClass RouteClass, spaceID string, sourceID string) string {
	return cachePrefix(routeClass, spaceID, SourceFingerprint(spaceID, sourceID))
}

// R2CacheKey is the object key of one cached Image Optimization. master is the
// preview kind the optimization reads, or "" when it reads the source itself.
func R2CacheKey(routeClass RouteClass, spaceID string, sourceID string, master PreviewKind, width int, quality int) string {
	input := "source"
	if master != "" {
		input = "master-" + string(master)
	}

	return cachePrefix(routeClass, spaceID, SourceFingerprint(spaceID, sourceID)) +
		input + "/w" + strconv.Itoa(width) + "-q" + strconv.Itoa(quality) + ".webp"
}

// SourceCacheTag is the edge cache tag every response derived from a source carries.
func SourceCacheTag(spaceID string, sourceID string) string {
	return "shutter-v1-" + SourceFingerprint(spaceID, sourceID)
}
