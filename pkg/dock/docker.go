package dock

import "strings"

// Adapts some of the logic from the actual Docker library's image parsing
// routines:
// https://github.com/docker/distribution/blob/release/2.7/reference/normalize.go
func ParseImage(image string) (string, string) {
	domain, remainder, found := strings.Cut(image, "/")
	if !found || (!strings.ContainsAny(domain, ".:") && domain != "localhost") {
		domain, remainder = "", image
	}

	imageName, imageVersion, tagged := strings.CutLast(remainder, ":")
	if !tagged {
		imageVersion = "unknown"
	}

	if domain != "" {
		imageName = domain + "/" + imageName
	}

	return imageName, imageVersion
}
