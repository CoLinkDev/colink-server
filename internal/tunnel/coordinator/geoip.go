package coordinator

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"time"

	maxminddb "github.com/oschwald/maxminddb-golang/v2"

	"colink-server/internal/model"
	"colink-server/internal/node"
)

type geoLocator struct {
	db *maxminddb.Reader
}

type geoRecord struct {
	Location struct {
		Latitude  *float64 `maxminddb:"latitude"`
		Longitude *float64 `maxminddb:"longitude"`
	} `maxminddb:"location"`
}

func loadGeoLocator(path string) (*geoLocator, error) {
	if path == "" {
		return &geoLocator{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load tunnel GeoIP database: %w", err)
	}
	db, err := maxminddb.OpenBytes(data)
	if err != nil {
		return nil, fmt.Errorf("open tunnel GeoIP database: %w", err)
	}
	return &geoLocator{db: db}, nil
}

func (g *geoLocator) lookup(rawIP string) *node.Location {
	if g == nil || g.db == nil {
		return nil
	}
	ip, err := netip.ParseAddr(rawIP)
	if err != nil {
		return nil
	}
	result := g.db.Lookup(ip.Unmap())
	if !result.Found() {
		return nil
	}
	var record geoRecord
	if err := result.Decode(&record); err != nil {
		return nil
	}
	if record.Location.Latitude == nil || record.Location.Longitude == nil {
		return nil
	}
	location := &node.Location{Latitude: *record.Location.Latitude, Longitude: *record.Location.Longitude}
	if !location.Valid() {
		return nil
	}
	return location
}

func (c *Coordinator) nodeLocation(ctx context.Context, candidate model.Node) *node.Location {
	if candidate.Latitude != nil && candidate.Longitude != nil {
		return &node.Location{Latitude: *candidate.Latitude, Longitude: *candidate.Longitude}
	}
	parsed, err := url.Parse(candidate.BaseURL)
	if err != nil || parsed.Hostname() == "" {
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addresses, err := c.lookupHost(lookupCtx, parsed.Hostname())
	if err != nil {
		return nil
	}
	for _, address := range addresses {
		if location := c.geo.lookup(address.String()); location != nil {
			return location
		}
	}
	return nil
}

func selectNode(candidates []model.Node, endpoints []*node.Location, locationFor func(model.Node) *node.Location) *model.Node {
	if len(candidates) == 0 {
		return nil
	}
	bestLoad := func(items []model.Node) model.Node {
		best := items[0]
		for _, candidate := range items[1:] {
			if candidate.ActiveTunnels < best.ActiveTunnels || candidate.ActiveTunnels == best.ActiveTunnels && candidate.ID.String() < best.ID.String() {
				best = candidate
			}
		}
		return best
	}
	knownEndpoints := make([]*node.Location, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint != nil {
			knownEndpoints = append(knownEndpoints, endpoint)
		}
	}
	if len(knownEndpoints) == 0 {
		best := bestLoad(candidates)
		return &best
	}
	type scoredNode struct {
		node     model.Node
		distance float64
	}
	scored := make([]scoredNode, 0, len(candidates))
	for _, candidate := range candidates {
		location := locationFor(candidate)
		if location == nil {
			continue
		}
		worst := 0.0
		for _, endpoint := range knownEndpoints {
			distance := haversine(location, endpoint)
			if distance > worst {
				worst = distance
			}
		}
		scored = append(scored, scoredNode{node: candidate, distance: worst})
	}
	if len(scored) == 0 {
		best := bestLoad(candidates)
		return &best
	}
	best := scored[0]
	for _, candidate := range scored[1:] {
		tied := math.Abs(candidate.distance-best.distance) < 1e-9
		if candidate.distance < best.distance && !tied || tied && (candidate.node.ActiveTunnels < best.node.ActiveTunnels || candidate.node.ActiveTunnels == best.node.ActiveTunnels && candidate.node.ID.String() < best.node.ID.String()) {
			best = candidate
		}
	}
	return &best.node
}

func haversine(a, b *node.Location) float64 {
	const earthRadiusKM = 6371.0088
	lat1 := a.Latitude * math.Pi / 180
	lat2 := b.Latitude * math.Pi / 180
	dLat := (b.Latitude - a.Latitude) * math.Pi / 180
	dLon := (b.Longitude - a.Longitude) * math.Pi / 180
	h := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1)*math.Cos(lat2)*math.Sin(dLon/2)*math.Sin(dLon/2)
	if h > 1 {
		h = 1
	}
	return 2 * earthRadiusKM * math.Asin(math.Sqrt(h))
}

func defaultLookupHost(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}
