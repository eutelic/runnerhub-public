package agent

import (
	"bytes"
	"context"
	"errors"
	"net"
	"slices"

	"github.com/eutelic/runnerhub/internal/core"
)

const wakePort = 9

// executeWakeHost takes nothing but a MAC address from the control plane, so
// it cannot be used to send other packets or to reach other destinations.
func (c *Client) executeWakeHost(ctx context.Context, cmd Command, r CommandResult) CommandResult {
	if c.cfg.Provider != cmd.Provider || cmd.WakeHost == nil {
		r.SafeError = "wake command does not match this enrolled provider"
		return r
	}
	mac, err := core.NormalizeMAC(cmd.WakeHost.MAC)
	if err != nil {
		r.SafeError = safe(err)
		return r
	}
	send := c.cfg.SendWakePacket
	if send == nil {
		send = sendWakePacket
	}
	if err := send(ctx, mac); err != nil {
		r.SafeError = safe(err)
		return r
	}
	r.OK = true
	return r
}

func magicPacket(mac net.HardwareAddr) []byte {
	return append(bytes.Repeat([]byte{0xff}, 6), bytes.Repeat(mac, 16)...)
}

type wakeInterface struct {
	flags net.Flags
	addrs []net.Addr
}

// wakeDestinations returns the limited broadcast address, which leaves through
// one interface only, and each usable interface's directed broadcast address.
func wakeDestinations(interfaces []wakeInterface) []net.IP {
	out := []net.IP{net.IPv4bcast.To4()}
	for _, i := range interfaces {
		if i.flags&net.FlagUp == 0 || i.flags&net.FlagLoopback != 0 || i.flags&net.FlagBroadcast == 0 {
			continue
		}
		for _, addr := range i.addrs {
			network, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := network.IP.To4()
			ones, bits := network.Mask.Size()
			// A /31 or /32 network has no broadcast address.
			if ip == nil || bits != 32 || ones > 30 {
				continue
			}
			broadcast := make(net.IP, 4)
			for b := range broadcast {
				broadcast[b] = ip[b] | ^network.Mask[b]
			}
			if !slices.ContainsFunc(out, broadcast.Equal) {
				out = append(out, broadcast)
			}
		}
	}
	return out
}

func sendWakePacket(_ context.Context, mac string) error {
	hardware, err := net.ParseMAC(mac)
	if err != nil {
		return err
	}
	// Without the interface list, the limited broadcast can still work.
	var interfaces []wakeInterface
	if found, err := net.Interfaces(); err == nil {
		for _, i := range found {
			if addrs, err := i.Addrs(); err == nil {
				interfaces = append(interfaces, wakeInterface{i.Flags, addrs})
			}
		}
	}
	// Go enables broadcast on UDP sockets.
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	return broadcastWake(hardware, wakeDestinations(interfaces), func(packet []byte, to *net.UDPAddr) error {
		_, err := conn.WriteToUDP(packet, to)
		return err
	})
}

// broadcastWake fails only if no destination accepted the packet.
func broadcastWake(mac net.HardwareAddr, destinations []net.IP, send func([]byte, *net.UDPAddr) error) error {
	packet := magicPacket(mac)
	var errs []error
	for _, ip := range destinations {
		if err := send(packet, &net.UDPAddr{IP: ip, Port: wakePort}); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == len(destinations) {
		return errors.Join(append([]error{errors.New("could not send the wake packet")}, errs...)...)
	}
	return nil
}
