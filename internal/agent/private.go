package agent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/semenov/homebase/internal/proto"
)

// A private app is reachable by name in a docker network of its own, which every
// app on the server is in. The networks are internal (no gateway), so
// joining one changes nothing else for a container.
//
// Docker resolves a network alias to the running containers that have it, and
// an alias can only be set when a container joins the network. So a new
// release first starts outside its app's network, and joins it under the
// app's name once it is healthy. With one network for all private apps it would
// have to leave and join again to get the name, which breaks the connections it
// already has to other private apps: they would hang, not fail.
const privateLabel = "ship.private"

func privateNetwork(app string) string { return "ship-app-" + app }

func privateURL(name string, port int) string { return fmt.Sprintf("http://%s:%d", name, port) }

// privateNames are the host names of a private app.
func privateNames(a *proto.App) []string { return append([]string{a.Name}, a.Aliases...) }

// checkPrivateName rejects names that mean something else inside containers.
func checkPrivateName(name string) error {
	if err := checkAppName(name); err != nil {
		return err
	}
	if name == "localhost" || strings.HasPrefix(name, "ship-") {
		return proto.Errf(proto.CodeConfig, "rename the app", "%q cannot be the address of a private app", name)
	}
	return nil
}

// checkPrivateNamesFree fails if another private app answers to one of a's
// names: docker would spread the requests over both.
func checkPrivateNamesFree(a *proto.App, except ...string) error {
	if !a.Private {
		return nil
	}
	apps, _ := listApps()
	for _, o := range apps {
		if !o.Private || o.Name == a.Name || slices.Contains(except, o.Name) {
			continue
		}
		for _, n := range privateNames(a) {
			if slices.Contains(privateNames(o), n) {
				return proto.Errf(proto.CodeConfig, "if nothing uses it any more: homebase alias rm "+n+" -a "+o.Name,
					"http://%s is already the address of app %q", n, o.Name)
			}
		}
	}
	return nil
}

// privateNetworks lists the networks of the private apps, except that of one.
func privateNetworks(except string) []string {
	out, _ := output("docker", "network", "ls", "--filter", "label="+privateLabel, "--format", "{{.Name}}")
	return slices.DeleteFunc(strings.Fields(out), func(n string) bool { return n == privateNetwork(except) })
}

func joinNetwork(network, container string, aliases ...string) error {
	args := []string{"network", "connect"}
	for _, n := range aliases {
		args = append(args, "--alias", n)
	}
	if out, err := combined("docker", append(args, network, container)...); err != nil && !strings.Contains(out, "already exists in network") {
		return &proto.Error{Code: proto.CodeContainer, Message: "cannot connect the container to docker network " + network, Logs: tail(out, 5)}
	}
	return nil
}

// createContainer creates a container that reaches the private apps, except
// the one it is a new release of ("" = none).
func createContainer(name, releaseOf string, args ...string) (string, error) {
	if out, err := combined("docker", append([]string{"create", "--name", name}, args...)...); err != nil {
		return out, err
	}
	for _, n := range privateNetworks(releaseOf) {
		if err := joinNetwork(n, name); err != nil {
			return err.Error(), err
		}
	}
	return "", nil
}

// startContainer is createContainer, and starts it. It returns docker's output.
func startContainer(name, releaseOf string, args ...string) (string, error) {
	if out, err := createContainer(name, releaseOf, args...); err != nil {
		return out, err
	}
	return combined("docker", "start", name)
}

// publish makes a new, healthy release answer at the private app's names.
func publish(container string, a *proto.App) error {
	progress("Publishing it to the other apps at http://%s", strings.Join(privateNames(a), ", http://"))
	network := privateNetwork(a.Name)
	if _, err := output("docker", "network", "inspect", network); err != nil {
		if out, err := combined("docker", "network", "create", "--internal", "--label", privateLabel+"="+a.Name, network); err != nil {
			return &proto.Error{Code: proto.CodeContainer, Message: "cannot create docker network " + network, Logs: tail(out, 5)}
		}
	}
	// the apps that run already: they join while running, without a restart
	names, _ := output("docker", "ps", "--filter", "label=ship.app", "--format", "{{.Names}}")
	members, _ := output("docker", "network", "inspect", "--format", "{{range .Containers}}{{.Name}} {{end}}", network)
	for _, c := range strings.Fields(names) {
		if c != container && !slices.Contains(strings.Fields(members), c) {
			if err := joinNetwork(network, c); err != nil {
				progress("warning: %v", err) // e.g. it just ended
			}
		}
	}
	return joinNetwork(network, container, privateNames(a)...)
}

// unpublish removes a private app's network, when the app is gone, renamed or
// public.
func unpublish(app string) {
	network := privateNetwork(app)
	members, err := output("docker", "network", "inspect", "--format", "{{range .Containers}}{{.Name}} {{end}}", network)
	if err != nil {
		return
	}
	for _, c := range strings.Fields(members) {
		combined("docker", "network", "disconnect", "-f", network, c)
	}
	combined("docker", "network", "rm", "-f", network)
}

// releaseOf is the app a new container of a must not join yet.
func releaseOf(a *proto.App) string {
	if a.Private {
		return a.Name
	}
	return ""
}
