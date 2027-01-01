package agent

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

// An app can have public ports of its own (`ports`), besides or instead of the
// proxy's route. Docker forwards them to the container in the kernel, so the
// app sees who is really there, and terminates TLS itself. They are published
// on IPv4 only: IPv6 would go through docker's own proxy process, which hides
// the sender. Docker's rules come before ufw's, so the ports are open without
// a rule there.
//
// Only one container can have a port, so a release of such an app can't start
// next to the current one: that is stopped first, and started again if the new
// one fails. `stop_first` asks for the same without ports, for apps whose
// files only one process may use.

// publicPorts are the docker flags that publish the app's ports.
func publicPorts(a *proto.App) []string {
	var args []string
	for _, p := range a.Ports {
		num, _, _ := strings.Cut(p, "/")
		args = append(args, "-p", "0.0.0.0:"+num+":"+p)
	}
	return args
}

// checkPortsFree fails if another app, or a program on the server, has one of
// a's public ports.
func checkPortsFree(a *proto.App) error {
	if len(a.Ports) == 0 {
		return nil
	}
	apps, err := listApps()
	if err != nil {
		return err
	}
	var own []string // held by the release that is running
	for _, o := range apps {
		if o.Current == nil {
			continue
		}
		if o.Name == a.Name {
			own = o.Ports
			continue
		}
		for _, p := range a.Ports {
			if slices.Contains(o.Ports, p) {
				return proto.Errf(proto.CodeConfig, "pick another port, or remove it from `ports` of that app", "port %s belongs to app %q", p, o.Name)
			}
		}
	}
	own = append(own, leftoverPorts(a)...)
	for _, p := range a.Ports {
		if !slices.Contains(own, p) && !publicPortFree(p) {
			return proto.Errf(proto.CodeConfig, "pick another port, or see what has it: ss -lntup", "port %s is in use on the server", p)
		}
	}
	return nil
}

func publicPortFree(p string) bool {
	num, kind, _ := strings.Cut(p, "/")
	if kind == "udp" {
		c, err := net.ListenPacket("udp4", ":"+num)
		if err == nil {
			c.Close()
		}
		return err == nil
	}
	l, err := net.Listen("tcp4", ":"+num)
	if err == nil {
		l.Close()
	}
	return err == nil
}

// healthy tells whether a release answers as `health` asks.
func healthy(rel *proto.Release, health string) bool {
	kind, port, _ := proto.PortHealth(health)
	if kind == "" {
		return probe(rel.HostPort, health)
	}
	// not through a published port: docker's proxy accepts connections there
	// even if nothing listens in the container
	ip := containerIP(rel.Container)
	return ip != "" && probePort(kind, net.JoinHostPort(ip, strconv.Itoa(port)))
}

// containerIP is a container's address in the ship network, "" if it isn't running.
func containerIP(container string) string {
	ip, err := output("docker", "inspect", "--format", `{{with index .NetworkSettings.Networks "`+shipNetwork+`"}}{{.IPAddress}}{{end}}`, container)
	if ip = strings.TrimSpace(ip); err != nil || net.ParseIP(ip) == nil { // docker 28 and newer print "invalid IP" for none
		return ""
	}
	return ip
}

func probePort(kind, addr string) bool {
	d := &net.Dialer{Timeout: 3 * time.Second}
	var c net.Conn
	var err error
	if kind == "tls" {
		// the certificate is the app's business, it may be self-signed
		c, err = tls.DialWithDialer(d, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
	} else {
		c, err = d.Dial("tcp", addr)
	}
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// answers waits until a release that was started again is healthy.
func answers(rel *proto.Release, health string, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if healthy(rel, health) {
			return true
		}
	}
	return false
}

// startPublic starts a container with public ports. A port can be taken for a
// moment, e.g. a UDP one by a program that got it for an outgoing request.
func startPublic(container string) (string, error) {
	for try := 0; ; try++ {
		out, err := combined("docker", "start", container)
		if err == nil || try == 20 || !strings.Contains(out, "already in use") && !strings.Contains(out, "already allocated") {
			return out, err
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// leftoverPorts are the ports of the app's containers, also of those that
// removeLeftovers is about to remove.
func leftoverPorts(a *proto.App) []string {
	ids, _ := output("docker", "ps", "-q", "--filter", "label=ship.app="+a.Name, "--filter", "label=ship.release")
	if ids = strings.TrimSpace(ids); ids == "" {
		return nil
	}
	out, _ := output("docker", append([]string{"inspect", "--format", "{{range $p, $b := .HostConfig.PortBindings}}{{$p}} {{end}}"}, strings.Fields(ids)...)...)
	return strings.Fields(out)
}

// removeLeftovers removes releases of an app that never went live because
// their deploy was cut off: they may have its ports.
func removeLeftovers(a *proto.App) {
	names, _ := output("docker", "ps", "-a", "--filter", "label=ship.app="+a.Name, "--filter", "label=ship.release", "--format", "{{.Names}}")
	for _, c := range strings.Fields(names) {
		if a.Current == nil || c != a.Current.Container {
			combined("docker", "rm", "-f", c)
		}
	}
}

// stopped is the current release while it makes room for the next one.
type stopped struct {
	rel    *proto.Release
	health string
}

// stopCurrent stops the app's release. If the server restarts before the
// deploy is over, docker starts this one again and not the new one.
func stopCurrent(a *proto.App) (*stopped, error) {
	s := &stopped{rel: a.Current, health: a.HealthPath}
	if was, err := loadApp(a.Name); err == nil {
		s.health = was.HealthPath // a has the new settings
	}
	if exec.Command("docker", "inspect", s.rel.Container).Run() != nil {
		return nil, nil // its container is gone, there is nothing to go back to
	}
	progress("Stopping the current release: only one can run at a time")
	combined("docker", "update", "--restart", "always", s.rel.Container)
	if out, err := combined("docker", "stop", "-t", "30", s.rel.Container); err != nil {
		combined("docker", "update", "--restart", "unless-stopped", s.rel.Container)
		return nil, &proto.Error{Code: proto.CodeContainer, Message: "cannot stop the current release", Logs: tail(out, 5)}
	}
	return s, nil
}

// startAgain brings the old release back after the new one failed with cause,
// and returns cause with what became of the old one.
func (s *stopped) startAgain(cause error) error {
	progress("The new release failed. Starting the previous one again")
	out, err := startPublic(s.rel.Container)
	combined("docker", "update", "--restart", "unless-stopped", s.rel.Container)
	var pe *proto.Error
	if !errors.As(cause, &pe) {
		pe = &proto.Error{Code: proto.CodeInternal, Message: cause.Error()}
	}
	if err == nil && answers(s.rel, s.health, 60*time.Second) {
		progress("The previous release is running again")
		pe.Message += " (the previous release is running again)"
		return pe
	}
	pe.Message += "; the previous release was started again, but does not answer: THE APP IS DOWN"
	if err != nil {
		pe.Message = strings.Replace(pe.Message, "was started again, but does not answer", "could not be started again", 1)
		pe.Logs = strings.TrimSpace(pe.Logs + "\n" + tail(out, 5))
	}
	pe.Hint = fmt.Sprintf("deploy a working version, or look at the old one on the server: docker logs %s", s.rel.Container)
	return pe
}
