package tagx

import "maps"

func Copy(raw map[string]string) map[string]string {
	ret := make(map[string]string)
	maps.Copy(ret, raw)
	return ret
}
