package agentsandbox

import (
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func stationMCPDelivery(in *ports.StationMCPDelivery) *capsuleproto.StationMCPDelivery {
	if in == nil {
		return nil
	}
	out := &capsuleproto.StationMCPDelivery{GatewayURL: in.GatewayURL, Lease: in.Lease, CA: in.CA}
	for _, server := range in.Servers {
		out.Servers = append(out.Servers, capsuleproto.StationMCPServer{Name: server.Name})
	}
	return out
}
