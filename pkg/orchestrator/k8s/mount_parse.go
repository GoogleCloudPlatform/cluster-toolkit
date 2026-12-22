// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8s

import (
	"fmt"
	"maps"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"hpc-toolkit/pkg/logging"

	"k8s.io/apimachinery/pkg/util/validation"
)

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

var defaultCloudMountSchemes = []string{GCSPrefix, "filestore://"}

func (sm *StorageManager) cloudMountSchemes() []string {
	raw := defaultCloudMountSchemes
	if sm != nil && sm.cloud != nil {
		raw = sm.cloud.CloudMountSchemes()
	}
	schemes := make([]string, 0, len(raw))
	for _, entry := range raw {
		s := strings.TrimSpace(entry)
		if s == "" || s == "nfs://" || slices.Contains(schemes, s) {
			continue
		}
		schemes = append(schemes, s)
	}
	return schemes
}

func (sm *StorageManager) isCloudMountSource(src string) bool {
	return slices.ContainsFunc(sm.cloudMountSchemes(), func(scheme string) bool {
		return strings.HasPrefix(src, scheme)
	})
}

func (sm *StorageManager) supportedMountSchemes() []string {
	if sm == nil || sm.cloud == nil {
		return []string{"nfs://"}
	}
	return append(sm.cloudMountSchemes(), "nfs://")
}

func formatSchemeList(schemes []string) string {
	switch len(schemes) {
	case 1:
		return schemes[0]
	case 2:
		return schemes[0] + " and " + schemes[1]
	default:
		return strings.Join(schemes[:len(schemes)-1], ", ") + ", and " + schemes[len(schemes)-1]
	}
}

func (sm *StorageManager) hasSupportedMountScheme(src string) bool {
	return strings.HasPrefix(src, "nfs://") || sm.isCloudMountSource(src)
}

func (sm *StorageManager) missingDestOrFormatErr(vStr string) error {
	if sm.hasSupportedMountScheme(vStr) {
		return fmt.Errorf("invalid volume format: %s. Missing destination.", vStr) //nolint:staticcheck // user-facing text kept unchanged
	}
	return fmt.Errorf("invalid volume format: %s. Expected format: <src>;<dest>[;<mode>][;profile=<profile>][;options=<options>][;attributes=<k=v,...>]", vStr)
}

// GCSFuseProfileStorageClasses maps each storage profile name and alias to its Cloud Storage FUSE StorageClass.
var GCSFuseProfileStorageClasses = map[string]string{
	"training":                 "gcsfusecsi-training",
	"checkpointing":            "gcsfusecsi-checkpointing",
	"serving":                  "gcsfusecsi-serving",
	"gcsfusecsi-training":      "gcsfusecsi-training",
	"gcsfusecsi-checkpointing": "gcsfusecsi-checkpointing",
	"gcsfusecsi-serving":       "gcsfusecsi-serving",
}

func normalizeProfileName(profile string) (string, error) {
	sc, ok := GCSFuseProfileStorageClasses[strings.ToLower(strings.TrimSpace(profile))]
	if !ok {
		return "", fmt.Errorf("unsupported storage profile %q. Supported values are: %s", profile, strings.Join(slices.Sorted(maps.Keys(GCSFuseProfileStorageClasses)), ", "))
	}
	return sc, nil
}

var volumeAttributeKeyPattern = regexp.MustCompile(`^` + volumeAttributeKeyCharset + `$`)

// profileOnlyVolumeAttributes override gcsfusecsi-* StorageClass parameters and have no effect on inline mounts.
var profileOnlyVolumeAttributes = map[string]bool{
	"anywhereCacheZones":                    true,
	"anywhereCacheTTL":                      true,
	"anywhereCacheAdmissionPolicy":          true,
	"bucketScanTimeout":                     true,
	"bucketScanResyncPeriod":                true,
	"fuseMemoryAllocatableFactor":           true,
	"fuseEphemeralStorageAllocatableFactor": true,
	"fuseFileCacheMediumPriority":           true,
}

func warnProfileOnlyAttributes(attrs map[string]string, src string) {
	var flagged []string
	for key := range attrs {
		if profileOnlyVolumeAttributes[key] {
			flagged = append(flagged, key)
		}
	}
	if len(flagged) == 0 {
		return
	}
	slices.Sort(flagged)
	logging.Warn("mount %q sets volume attribute(s) %s without profile=. These override storage profile StorageClass parameters and are expected to have no effect on an inline mount. Add profile=<training|checkpointing|serving> if you intended them to apply.",
		src, strings.Join(flagged, ", "))
}

// reservedVolumeAttributes are derived by gcluster from other --mount segments, so
// accepting them from attributes= would give the rendered manifest two sources of
// truth. Keys here MUST stay in sync with those written by gke.buildGCSFuseVolumeSpec.
// Matching is case sensitive, as the GCSFuse CSI driver treats attribute keys.
var reservedVolumeAttributes = map[string]string{
	"mountOptions": "use options=<opt1>,<opt2> instead, which gcluster renders into the correct field for both inline and storage-profile mounts",
	"bucketName":   "the bucket is taken from the mount source (the first --mount field, gs://<bucket>)",
}

// volumeAttributeSeparator splits on ',' only when followed by `<key>=`, allowing comma-separated attribute values.
var volumeAttributeSeparator = regexp.MustCompile(`^[,\s]*(?:` + volumeAttributeKeyCharset + `\s*=|$)`)

func splitVolumeAttributes(raw string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != ',' {
			continue
		}
		if !volumeAttributeSeparator.MatchString(raw[i+1:]) {
			continue
		}
		parts = append(parts, raw[start:i])
		start = i + 1
	}
	return append(parts, raw[start:])
}

func parseVolumeAttributes(raw string) (map[string]string, error) {
	attrs := map[string]string{}
	for _, kv := range splitVolumeAttributes(raw) {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		pair := strings.SplitN(kv, "=", 2)
		if len(pair) != 2 || strings.TrimSpace(pair[0]) == "" {
			return nil, fmt.Errorf("invalid volume attribute %q. Expected format: attributes=<key>=<value>[,<key>=<value>...]", kv)
		}
		key := strings.TrimSpace(pair[0])
		if !volumeAttributeKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("invalid volume attribute key %q. Keys may only contain letters, digits, '.', '_' and '-'", key)
		}
		if hint, reserved := reservedVolumeAttributes[key]; reserved {
			return nil, fmt.Errorf("volume attribute %q is not accepted; %s", key, hint)
		}
		if _, dup := attrs[key]; dup {
			return nil, fmt.Errorf("duplicate volume attribute key %q", key)
		}
		val := strings.TrimSpace(pair[1])
		if val == "" {
			if key == AnywhereCacheZonesAttribute {
				return nil, fmt.Errorf("invalid volume attribute %q: value must not be empty (use %s=%s to disable Rapid Cache)", kv, AnywhereCacheZonesAttribute, AnywhereCacheOffValue)
			}
			return nil, fmt.Errorf("invalid volume attribute %q: value must not be empty", kv)
		}
		attrs[key] = val
	}
	if len(attrs) == 0 {
		return nil, fmt.Errorf("attributes= was specified but no key=value pairs were provided")
	}
	return attrs, nil
}

func repeatedSegmentErr(segment, vStr, joinHint string) error {
	return fmt.Errorf("%s may only be specified once per --mount, but %q specifies it more than once.%s",
		segment, vStr, joinHint)
}

func parseMountSegments(segments []string, vStr string, pm *ParsedMount) (mountSegments, error) {
	var out mountSegments
	modeSet := false
	optionsSet := false
	attributesSet := false

	for _, part := range segments {
		switch {
		case part == "ro" || part == "rw":
			if modeSet {
				return out, repeatedSegmentErr("ro/rw mode", vStr,
					" Specify the access mode once: ro or rw")
			}
			modeSet = true
			pm.ReadOnly = part == "ro"
		case strings.HasPrefix(part, "options="):
			if optionsSet {
				return out, repeatedSegmentErr("options=", vStr,
					" Pass every mount option in one comma separated list instead: options=<opt1>,<opt2>")
			}
			optionsSet = true
			pm.Options = strings.TrimPrefix(part, "options=")
		case strings.HasPrefix(part, "profile="):
			if out.ProfileSet {
				return out, repeatedSegmentErr("profile=", vStr,
					" A mount is backed by exactly one storage profile; use a second --mount to read the same bucket through another profile")
			}
			out.RawProfile = strings.TrimPrefix(part, "profile=")
			out.ProfileSet = true
		case strings.HasPrefix(part, "attributes="):
			if attributesSet {
				return out, repeatedSegmentErr("attributes=", vStr,
					" Pass every attribute in one comma separated list instead: attributes=<k1>=<v1>,<k2>=<v2>")
			}
			attributesSet = true
			attrs, err := parseVolumeAttributes(strings.TrimPrefix(part, "attributes="))
			if err != nil {
				return out, err
			}
			pm.Attributes = attrs
		default:
			return out, fmt.Errorf("invalid volume option or mode: %s", part)
		}
	}

	return out, nil
}

func validateGCSOnlySegments(pm ParsedMount, profileSet bool) error {
	if strings.HasPrefix(pm.Src, GCSPrefix) {
		return nil
	}

	var unsupportedSegments []string
	if pm.Options != "" {
		unsupportedSegments = append(unsupportedSegments, "options=")
	}
	if profileSet {
		unsupportedSegments = append(unsupportedSegments, "profile=")
	}
	if len(pm.Attributes) > 0 {
		unsupportedSegments = append(unsupportedSegments, "attributes=")
	}
	if len(unsupportedSegments) == 0 {
		return nil
	}

	return fmt.Errorf("volume source %q is not a GCS bucket; %s can only be used with GCS fuse volumes (gs://...)",
		pm.Src, strings.Join(unsupportedSegments, ", "))
}

func splitGCSOptionKeyValue(opt string) (key, sep, val string) {
	if idx := strings.IndexAny(opt, "=:"); idx >= 0 {
		return opt[:idx], opt[idx : idx+1], opt[idx+1:]
	}
	return opt, "", ""
}

func hasDotPathSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func validateOnlyDirOption(opt, sep, val string, seenOnlyDir *bool) error {
	if sep == "" {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' requires a directory value (e.g., options=only-dir=<dir>)", opt)
	}
	if strings.Contains(val, "\\") || hasControlChar(val) {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must use forward slashes '/' and contain no control characters", opt)
	}
	trimmed := strings.Trim(val, "/")
	if strings.TrimSpace(trimmed) == "" {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must not be empty or root '/'", opt)
	}
	if strings.TrimSpace(trimmed) != trimmed {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must not have leading or trailing whitespace", opt)
	}
	if hasDotPathSegment(trimmed) {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must not contain '.' or '..' path segments", opt)
	}
	if *seenOnlyDir {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' may only be specified once per --mount", opt)
	}
	*seenOnlyDir = true
	return nil
}

func rejectDisallowedGCSOptionToken(opt, token string) error {
	switch token {
	case "defaults", "_netdev":
		return fmt.Errorf("invalid GCSFuse mount option %q: fstab-only options are not supported by the Cloud Storage FUSE CSI driver; remove %q from options=", opt, opt)
	case "ro", "rw", "o=ro", "o=rw":
		mode := strings.TrimPrefix(token, "o=")
		return fmt.Errorf("invalid GCSFuse mount option %q: specify the access mode as a ';%s' --mount segment instead of in options= (e.g., gs://<bucket>;<dest>;%s)", opt, mode, mode)
	}
	return nil
}

func validateGCSMountOptionToken(opt string, seenOnlyDir *bool) error {
	token := strings.TrimLeft(opt, "-")
	if err := rejectDisallowedGCSOptionToken(opt, token); err != nil {
		return err
	}
	key, sep, val := splitGCSOptionKeyValue(token)
	if key == "only-dir" || key == "only_dir" {
		if err := validateOnlyDirOption(opt, sep, val, seenOnlyDir); err != nil {
			return err
		}
	}
	if key == "implicit_dirs" || key == "only_dir" {
		hyphenated := strings.Replace(key, "_", "-", 1)
		suggestSep := sep
		if key == "only_dir" && sep != "" {
			suggestSep = "="
		}
		return fmt.Errorf("invalid GCSFuse mount option %q: the Cloud Storage FUSE CSI driver uses hyphenated %q (not fstab-style %q). Use %q in options= instead", opt, hyphenated, key, hyphenated+suggestSep+val)
	}
	if token != opt {
		if token == "" {
			return fmt.Errorf("invalid GCSFuse mount option %q: flag name is empty", opt)
		}
		return fmt.Errorf("invalid GCSFuse mount option %q: omit leading '-' in options= (the Cloud Storage FUSE CSI driver prepends '--' automatically). Use %q in options= instead", opt, token)
	}
	return nil
}

func validateGCSMountOptions(options string) error {
	seenOnlyDir := false
	for _, opt := range SplitMountOptions(options) {
		if err := validateGCSMountOptionToken(opt, &seenOnlyDir); err != nil {
			return err
		}
	}
	return nil
}

func validateAndNormalizeGCSMount(pm *ParsedMount, hasProfile bool) error {
	if !strings.HasPrefix(pm.Src, GCSPrefix) {
		return nil
	}
	if pm.SubPath != "" {
		if err := validateGCSSubPath(pm.Src, pm.SubPath, pm.Options, hasProfile); err != nil {
			return err
		}
	}
	if err := validateGCSMountOptions(pm.Options); err != nil {
		return err
	}
	if pm.SubPath != "" {
		pm.SubPath = path.Clean(pm.SubPath)
	}
	if pm.Options != "" {
		pm.Options = normalizeGCSMountOptions(pm.Options)
	}
	return nil
}

func validateGCSSubPath(src, subPath, options string, hasProfile bool) error {
	if strings.Contains(subPath, "\\") || hasControlChar(subPath) {
		return fmt.Errorf("invalid GCS mount %q: sub-path %q must use forward slashes '/' and contain no control characters", src+"/"+subPath, subPath)
	}
	if hasDotPathSegment(subPath) {
		return fmt.Errorf("invalid GCS mount %q: sub-path %q must not contain '.' or '..' path segments", src+"/"+subPath, subPath)
	}
	if !hasProfile {
		if strings.Contains(subPath, ",") {
			return fmt.Errorf("inline GCS mount subpath %q cannot contain ',' because volumeAttributes.mountOptions is comma-delimited; mount the bucket or a comma-free parent prefix, use a pre-existing PVC, or use profile=<training|checkpointing|serving> (GKE %s+) to mount via Pod subPath", subPath, MinGCSFuseProfileGKEVersion)
		}
		if strings.TrimSpace(subPath) != subPath {
			return fmt.Errorf("inline GCS mount subpath %q must not have leading or trailing whitespace", subPath)
		}
	}
	for _, opt := range SplitMountOptions(options) {
		key, _, _ := splitGCSOptionKeyValue(strings.TrimLeft(opt, "-"))
		if key == "only-dir" || key == "only_dir" {
			return fmt.Errorf("mount %q specifies both a GCS subpath (%q) and %q in options=. Specify the subpath either in the URI (%s/%s without only-dir in options=) or on the bare bucket (%s with options=only-dir=<dir>), not both",
				src+"/"+subPath, subPath, opt, src, subPath, src)
		}
	}
	return nil
}

func normalizeGCSMountOptions(options string) string {
	opts := SplitMountOptions(options)
	for i, opt := range opts {
		if key, sep, val := splitGCSOptionKeyValue(opt); key == "only-dir" && sep != "" {
			opts[i] = "only-dir=" + path.Clean(strings.Trim(val, "/"))
		}
	}
	slices.Sort(opts)
	return strings.Join(slices.Compact(opts), ",")
}

// canonicalMountSourceKey computes the duplicate-detection source and options key.
// For inline GCS mounts, only-dir=<dir> is equivalent to gs://<bucket>/<dir>.
func canonicalMountSourceKey(src, subPath, options string, hasProfile bool) (dupSrc, optsForKey string) {
	dupSrc = src
	if subPath != "" {
		return src + "/" + subPath, options
	}
	if !strings.HasPrefix(src, GCSPrefix) || hasProfile || options == "" {
		return dupSrc, options
	}
	var remaining []string
	for _, opt := range SplitMountOptions(options) {
		key, _, val := splitGCSOptionKeyValue(opt)
		if key == "only-dir" {
			dupSrc = src + "/" + val
			continue
		}
		remaining = append(remaining, opt)
	}
	return dupSrc, strings.Join(remaining, ",")
}

// HasImplicitDirsOption reports whether a comma-separated GCSFuse mountOptions string
// already configures implicit-dirs (including explicit opt-out).
func HasImplicitDirsOption(options string) bool {
	for _, token := range SplitMountOptions(options) {
		key, _, _ := splitGCSOptionKeyValue(token)
		if key == "implicit-dirs" {
			return true
		}
	}
	return false
}

// ParseSingleVolume parses and normalizes one --mount value.
func (sm *StorageManager) ParseSingleVolume(vStr string) (ParsedMount, error) {
	parts := strings.Split(vStr, ";")
	if len(parts) < 2 {
		return ParsedMount{}, sm.missingDestOrFormatErr(vStr)
	}

	pm := ParsedMount{
		Src:      parts[0],
		Dest:     parts[1],
		ReadOnly: true, // default
	}

	segments, err := parseMountSegments(parts[2:], vStr, &pm)
	if err != nil {
		return ParsedMount{}, err
	}

	if err := sm.validateMountDest(vStr, pm.Src, pm.Dest); err != nil {
		return ParsedMount{}, err
	}

	if err := validateGCSOnlySegments(pm, segments.ProfileSet); err != nil {
		return ParsedMount{}, err
	}

	if err := resolveMountSourceAndSubPath(&pm); err != nil {
		return ParsedMount{}, err
	}

	if err := validateAndNormalizeGCSMount(&pm, segments.ProfileSet); err != nil {
		return ParsedMount{}, err
	}

	if segments.ProfileSet {
		sc, err := normalizeProfileName(segments.RawProfile)
		if err != nil {
			return ParsedMount{}, err
		}
		pm.Profile = sc
	}

	if err := sm.validateSrcScheme(pm.Src, vStr); err != nil {
		return ParsedMount{}, err
	}

	if strings.HasPrefix(pm.Src, "nfs://") {
		canonicalSrc, err := canonicalizeNFSMountSrc(pm.Src)
		if err != nil {
			return ParsedMount{}, err
		}
		pm.Src = canonicalSrc
	}

	return pm, nil
}

func (sm *StorageManager) validateMountDest(vStr, src, dest string) error {
	if src == "" || dest == "" || dest == "ro" || dest == "rw" {
		return sm.missingDestOrFormatErr(vStr)
	}
	if !strings.HasPrefix(dest, "/") {
		return fmt.Errorf("invalid volume format: %s. Mount destination %q must be an absolute path starting with '/'", vStr, dest)
	}
	return nil
}

func formatHostBracketed(host string) string {
	if strings.Contains(host, ":") && (!strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]")) {
		return "[" + host + "]"
	}
	return host
}

func formatNFSExport(server, exportPath string) string {
	return formatHostBracketed(server) + ":" + exportPath
}

func canonicalizeNFSMountSrc(src string) (string, error) {
	server, share, err := parseNFSSource(src)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("nfs://%s/%s", formatHostBracketed(server), share), nil
}

func resolveMountSourceAndSubPath(pm *ParsedMount) error {
	if strings.HasPrefix(pm.Src, GCSPrefix) {
		bucket, subPath, err := splitGCSSource(pm.Src)
		if err != nil {
			return err
		}
		pm.Src = GCSPrefix + bucket
		pm.SubPath = subPath
		return nil
	}
	if isPVCMountSource(pm.Src) {
		claim, subPath, err := splitPVCSource(pm.Src)
		if err != nil {
			return err
		}
		pm.Src = claim
		pm.SubPath = subPath
	}
	return nil
}

func splitPVCSource(src string) (claim string, subPath string, err error) {
	if strings.Contains(src, "\\") {
		return "", "", fmt.Errorf("invalid PVC mount %q: use forward slashes '/' in PVC sub-paths", src)
	}
	if hasControlChar(src) {
		return "", "", fmt.Errorf("invalid PVC mount %q: must not contain control characters", src)
	}
	claim, rawSub, hasSlash := strings.Cut(src, "/")
	if claim == "." || claim == ".." {
		return "", "", fmt.Errorf("invalid PVC mount %q: PVC claim name is invalid (for host paths, use an absolute path starting with '/')", src)
	}
	if errs := validation.IsDNS1123Subdomain(claim); len(errs) > 0 {
		return "", "", fmt.Errorf("invalid PVC mount %q: claim name %q is not a valid Kubernetes DNS-1123 subdomain (%s)", src, claim, errs[0])
	}
	if !hasSlash {
		return claim, "", nil
	}
	if slices.Contains(strings.Split(rawSub, "/"), "..") {
		return "", "", fmt.Errorf("invalid PVC mount %q: sub-path %q must not contain '..' path traversal segments", src, rawSub)
	}
	subPath = strings.Trim(rawSub, "/")
	if subPath != "" {
		subPath = path.Clean(subPath)
		if subPath == "." {
			subPath = ""
		}
	}
	return claim, subPath, nil
}

func parseNFSSource(src string) (server string, share string, err error) {
	trimmed := strings.TrimPrefix(src, "nfs://")
	rawServer, rawPath, hasSlash := strings.Cut(trimmed, "/")
	if rawServer == "" {
		return "", "", fmt.Errorf(
			"invalid NFS mount %q: server host is missing. Expected format: nfs://<server>/<export_path>;<dest>",
			src)
	}
	if !hasSlash || strings.Trim(rawPath, "/") == "" {
		return "", "", fmt.Errorf(
			"invalid NFS mount %q: export path is missing or root '/'. Expected format: nfs://<server>/<export_path>;<dest> "+
				"(for NFSv4 root exports '/', pre-provision a PV/PVC and mount it with --mount \"<pvc-name>;<dest>\")",
			src)
	}

	server, err = parseNFSServerHost(src, rawServer)
	if err != nil {
		return "", "", err
	}

	rawShare := strings.Trim(rawPath, "/")
	if strings.Contains(rawShare, "\\") {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q must use forward slashes '/'", src, rawPath)
	}
	if hasControlChar(rawShare) {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q must not contain control characters", src, rawPath)
	}
	if slices.Contains(strings.Split(rawShare, "/"), "..") {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q must not contain '..' path traversal segments", src, rawShare)
	}
	share = path.Clean(rawShare)
	if share == "." {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q is invalid. Expected format: nfs://<server>/<export_path>;<dest>", src, rawPath)
	}
	return server, share, nil
}

func validateNFSPort(src, port string) error {
	if port == "2049" {
		return nil
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNum == 0 || strings.HasPrefix(port, "0") {
		return fmt.Errorf(
			"invalid NFS mount %q: invalid port %q. Expected format: nfs://<server>/<export_path>;<dest> (omit ':' after the server host unless specifying port 2049)",
			src, port)
	}
	return fmt.Errorf(
		"invalid NFS mount %q: custom port %q is not supported by static NFS gateways (Kubernetes spec.nfs defaults to port 2049). "+
			"Pre-provision a PV/PVC with mountOptions (e.g. port=20490) and mount it with --mount \"<pvc-name>;<dest>\"",
		src, port)
}

func splitNFSServerHostPort(src, rawServer string) (host string, bracketed bool, err error) {
	bracketed = strings.ContainsAny(rawServer, "[]")
	h, port, splitErr := net.SplitHostPort(rawServer)
	if splitErr == nil {
		if err := validateNFSPort(src, port); err != nil {
			return "", bracketed, err
		}
		return h, bracketed, nil
	}
	if bracketed {
		if !strings.HasPrefix(rawServer, "[") || !strings.HasSuffix(rawServer, "]") {
			return "", true, fmt.Errorf("invalid NFS mount %q: malformed bracketed IPv6 server address %q", src, rawServer)
		}
		return rawServer[1 : len(rawServer)-1], true, nil
	}
	if strings.Contains(rawServer, ":") {
		return "", false, fmt.Errorf("invalid NFS mount %q: unbracketed colon in server %q (wrap IPv6 addresses in brackets, e.g. nfs://[fd12::1]/export, and omit ports other than 2049)", src, rawServer)
	}
	return rawServer, false, nil
}

func parseNFSServerHost(src, rawServer string) (string, error) {
	host, bracketed, err := splitNFSServerHostPort(src, rawServer)
	if err != nil {
		return "", err
	}
	if host == "" {
		return "", fmt.Errorf("invalid NFS mount %q: server host is missing. Expected format: nfs://<server>/<export_path>;<dest>", src)
	}
	if strings.ContainsAny(host, " \t\r\n") || hasControlChar(host) {
		return "", fmt.Errorf("invalid NFS mount %q: server host %q must not contain whitespace or control characters", src, rawServer)
	}
	if bracketed {
		ip := net.ParseIP(host)
		if ip == nil || ip.To4() != nil {
			return "", fmt.Errorf("invalid NFS mount %q: invalid IPv6 server address %q", src, rawServer)
		}
		return ip.String(), nil
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	lowerHost := strings.ToLower(host)
	trimmedDot := strings.TrimSuffix(lowerHost, ".")
	if trimmedDot == "" || len(validation.IsDNS1123Subdomain(trimmedDot)) > 0 || isAllDigits(trimmedDot[strings.LastIndex(trimmedDot, ".")+1:]) {
		return "", fmt.Errorf("invalid NFS mount %q: invalid server host %q", src, rawServer)
	}
	return lowerHost, nil
}

func extractHost(hostStr string) string {
	h, _, err := net.SplitHostPort(hostStr)
	if err == nil {
		return h
	}
	h = hostStr
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return h
}

func (sm *StorageManager) validateSrcScheme(src string, vStr string) error {
	first, _, _ := strings.Cut(src, "/")
	if !strings.Contains(first, ":") {
		return nil
	}
	if strings.HasPrefix(src, "nfs://") {
		return nil
	}
	if sm.isCloudMountSource(src) {
		_, remaining, _ := strings.Cut(src, "://")
		// If the source contains a colon after the scheme (e.g., in IPv6 addresses or port),
		// verify that the host part is a valid IP address if it is IPv6.
		if strings.Contains(remaining, ":") {
			host, _, _ := strings.Cut(remaining, "/")
			actualHost := extractHost(host)
			if strings.Contains(actualHost, ":") {
				if net.ParseIP(actualHost) == nil {
					return fmt.Errorf("invalid volume format: %s", vStr)
				}
			}
		}
		return nil
	}
	scheme, _, _ := strings.Cut(src, ":")
	supported := sm.supportedMountSchemes()
	noun := "schemes are"
	if len(supported) == 1 {
		noun = "scheme is"
	}
	return fmt.Errorf("invalid volume format: %s. unsupported scheme: %s. Only %s %s supported. To mount an existing PVC (including for other storage types), specify the volume claim name directly without a URI scheme prefix (e.g. '<pvc-name>;<destination>')", vStr, scheme, formatSchemeList(supported), noun)
}
