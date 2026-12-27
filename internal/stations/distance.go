package stations

import "math"

// CalculateDistance is calculateDistance from src/utils/index.ts: the
// great-circle distance in metres between two points (haversine formula).
//
// The float64() conversions keep every product rounded on its own, as in
// JavaScript; without them the Go compiler may fuse a multiply and an add
// into one instruction on arm64 and get a different last bit.
//
// Math.sin, Math.cos and Math.atan2 are not specified to the last bit, and
// V8's and Go's implementations can differ in the last place, so the result is
// not always bit-for-bit the same as in Node. In the golden test nine values
// in ten are identical, the largest difference is a tenth of a micrometre (on
// distances of thousands of kilometres), and Math.round of the distance, which
// is what the server shows, is the same every time.
func CalculateDistance(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371000
	dLat := float64((lat2-lat1)*math.Pi) / 180
	dLon := float64((lon2-lon1)*math.Pi) / 180
	sinLat := math.Sin(dLat / 2)
	sinLon := math.Sin(dLon / 2)
	cosLat1 := math.Cos(float64(lat1*math.Pi) / 180)
	cosLat2 := math.Cos(float64(lat2*math.Pi) / 180)
	a := float64(sinLat*sinLat) +
		float64(float64(float64(cosLat1*cosLat2)*sinLon)*sinLon)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
	return R * c
}
