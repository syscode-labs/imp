//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	"github.com/vishvananda/netlink"
)

// LinuxNetManager implements NetManager using netlink (bridge+TAP) and
// nft or iptables (NAT). Safe for concurrent use; netlink calls are
// serialised by the kernel.
type LinuxNetManager struct {
	natBackend string // "nftables" or "iptables"
}

// NewLinuxNetManager creates a LinuxNetManager and auto-detects the NAT backend.
// Prefers nftables; falls back to iptables if nft binary is not in PATH.
func NewLinuxNetManager() *LinuxNetManager {
	backend := "nftables"
	if _, err := exec.LookPath("nft"); err != nil {
		backend = "iptables"
	}
	return &LinuxNetManager{natBackend: backend}
}

// EnsureNetwork creates bridge bridgeName with gatewayIP/prefixLen if it does
// not already exist, then sets it up. Idempotent.
func (m *LinuxNetManager) EnsureNetwork(_ context.Context, bridgeName, gatewayIP string, prefixLen int) error {
	link, err := netlink.LinkByName(bridgeName)
	if err == nil {
		// Bridge already exists — ensure gateway IP is assigned and link is up.
		addr := &netlink.Addr{
			IPNet: &net.IPNet{
				IP:   net.ParseIP(gatewayIP).To4(),
				Mask: net.CIDRMask(prefixLen, 32),
			},
		}
		if addErr := netlink.AddrAdd(link, addr); addErr != nil && !errors.Is(addErr, os.ErrExist) {
			return fmt.Errorf("assign %s/%d to existing bridge %s: %w", gatewayIP, prefixLen, bridgeName, addErr)
		}
		return netlink.LinkSetUp(link)
	}

	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: bridgeName}}
	if err := netlink.LinkAdd(br); err != nil {
		return fmt.Errorf("create bridge %s: %w", bridgeName, err)
	}

	// Re-fetch link after creation to get updated attrs.
	link, err = netlink.LinkByName(bridgeName)
	if err != nil {
		return fmt.Errorf("fetch bridge %s after create: %w", bridgeName, err)
	}

	addr := &netlink.Addr{
		IPNet: &net.IPNet{
			IP:   net.ParseIP(gatewayIP).To4(),
			Mask: net.CIDRMask(prefixLen, 32),
		},
	}
	if err := netlink.AddrAdd(link, addr); err != nil {
		return fmt.Errorf("assign %s/%d to bridge %s: %w", gatewayIP, prefixLen, bridgeName, err)
	}
	return netlink.LinkSetUp(link)
}

// SetupVM creates TAP device tapName, attaches it to bridgeName, and sets it up.
func (m *LinuxNetManager) SetupVM(_ context.Context, tapName, bridgeName, _ string) error {
	// Check if TAP already exists; create it if not.
	tapLink, err := netlink.LinkByName(tapName)
	if err != nil {
		tap := &netlink.Tuntap{
			LinkAttrs: netlink.LinkAttrs{Name: tapName},
			Mode:      netlink.TUNTAP_MODE_TAP,
		}
		if err := netlink.LinkAdd(tap); err != nil {
			return fmt.Errorf("create tap %s: %w", tapName, err)
		}
		tapLink, err = netlink.LinkByName(tapName)
		if err != nil {
			return fmt.Errorf("get tap %s after create: %w", tapName, err)
		}
	}

	br, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return fmt.Errorf("get bridge %s: %w", bridgeName, err)
	}
	if err := netlink.LinkSetMaster(tapLink, br); err != nil {
		return fmt.Errorf("attach %s to bridge %s: %w", tapName, bridgeName, err)
	}
	return netlink.LinkSetUp(tapLink)
}

// TeardownVM removes TAP device tapName. No-op if the device does not exist.
func (m *LinuxNetManager) TeardownVM(_ context.Context, tapName string) error {
	link, err := netlink.LinkByName(tapName)
	if err != nil {
		// Device not found — already gone, treat as success.
		return nil
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("delete tap %s: %w", tapName, err)
	}
	return nil
}

// EnsureNAT installs a MASQUERADE rule for subnet on egressIface.
// If egressIface is empty, the default-route interface is auto-detected.
// Uses nftables if available, otherwise iptables. Idempotent.
func (m *LinuxNetManager) EnsureNAT(_ context.Context, subnet, egressIface string) error {
	if egressIface == "" {
		iface, err := defaultRouteIface()
		if err != nil {
			return fmt.Errorf("detect egress interface: %w", err)
		}
		egressIface = iface
	}
	if m.natBackend == "nftables" {
		return ensureNATNftables(subnet, egressIface)
	}
	return ensureNATIptables(subnet, egressIface)
}

// defaultRouteIface returns the network interface on the default IPv4 route.
func defaultRouteIface() (string, error) {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return "", fmt.Errorf("list routes: %w", err)
	}
	for _, r := range routes {
		if r.Dst == nil { // default route: Dst == nil
			link, err := netlink.LinkByIndex(r.LinkIndex)
			if err != nil {
				return "", fmt.Errorf("get default route link: %w", err)
			}
			return link.Attrs().Name, nil
		}
	}
	return "", fmt.Errorf("no default route found")
}

// ensureNATNftables adds a MASQUERADE rule via nft.
func ensureNATNftables(subnet, egressIface string) error {
	_ = exec.Command("nft", "add", "table", "ip", "imp_nat").Run()                                                               //nolint:errcheck,gosec
	_ = exec.Command("nft", "add", "chain", "ip", "imp_nat", "postrouting", "{ type nat hook postrouting priority 100; }").Run() //nolint:errcheck,gosec

	// Check whether a rule for this subnet is already present.
	//nolint:gosec
	if out, err := exec.Command("nft", "list", "chain", "ip", "imp_nat", "postrouting").Output(); err == nil {
		if strings.Contains(string(out), subnet) {
			return nil // rule already installed
		}
	}

	rule := fmt.Sprintf("ip saddr %s oifname %q masquerade", subnet, egressIface)
	//nolint:gosec // G204: subnet and egressIface are controlled values
	if out, err := exec.Command("nft", "add", "rule", "ip", "imp_nat", "postrouting", rule).CombinedOutput(); err != nil {
		return fmt.Errorf("nft add rule: %w: %s", err, out)
	}
	return nil
}

// ensureNATIptables adds a MASQUERADE rule via iptables (skips if already present).
func ensureNATIptables(subnet, egressIface string) error {
	// -C checks for existence — if it succeeds the rule is already installed.
	//nolint:gosec
	check := exec.Command("iptables", "-t", "nat", "-C", "POSTROUTING", "-s", subnet, "-o", egressIface, "-j", "MASQUERADE")
	if check.Run() == nil {
		return nil
	}
	//nolint:gosec // G204: inputs are controlled values
	out, err := exec.Command("iptables", "-t", "nat", "-A", "POSTROUTING", "-s", subnet, "-o", egressIface, "-j", "MASQUERADE").CombinedOutput()
	if err != nil {
		return fmt.Errorf("iptables: %w: %s", err, out)
	}
	return nil
}

// RemoveNAT removes the MASQUERADE rule for subnet on egressIface.
// Idempotent — no-op if the rule does not exist. Uses the same backend
// (nftables or iptables) chosen at construction time.
func (m *LinuxNetManager) RemoveNAT(_ context.Context, subnet, egressIface string) error {
	if egressIface == "" {
		iface, err := defaultRouteIface()
		if err != nil {
			return fmt.Errorf("detect egress interface: %w", err)
		}
		egressIface = iface
	}
	if m.natBackend == "nftables" {
		return removeNATNftables(subnet, egressIface)
	}
	return removeNATIptables(subnet, egressIface)
}

// removeNATNftables removes the per-subnet MASQUERADE rule from the imp_nat chain.
// Uses handle-based deletion to avoid removing unrelated rules.
func removeNATNftables(subnet, _ string) error {
	//nolint:gosec
	out, err := exec.Command("nft", "-a", "list", "chain", "ip", "imp_nat", "postrouting").Output()
	if err != nil {
		return nil // chain doesn't exist — idempotent
	}
	handle := findNftHandle(string(out), subnet)
	if handle == "" {
		return nil // rule not found — idempotent
	}
	//nolint:gosec // G204: handle is a number parsed from nft output
	if out2, err := exec.Command("nft", "delete", "rule", "ip", "imp_nat", "postrouting", "handle", handle).CombinedOutput(); err != nil {
		return fmt.Errorf("nft delete rule: %w: %s", err, out2)
	}
	return nil
}

// findNftHandle returns the handle number for the first rule in nft -a list output
// that contains subnet. Returns "" if not found.
func findNftHandle(output, subnet string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, subnet) {
			if idx := strings.Index(line, "# handle "); idx >= 0 {
				rest := strings.TrimSpace(line[idx+len("# handle "):])
				if fields := strings.Fields(rest); len(fields) > 0 {
					return fields[0]
				}
			}
		}
	}
	return ""
}

// removeNATIptables deletes the MASQUERADE rule via iptables -D.
// Idempotent: treats "not found" (exit 1) as success.
func removeNATIptables(subnet, egressIface string) error {
	// -C checks whether the rule exists. Non-zero exit means not found — nothing to remove.
	//nolint:gosec // G204: subnet and egressIface are controlled values
	check := exec.Command("iptables", "-t", "nat", "-C", "POSTROUTING",
		"-s", subnet, "-o", egressIface, "-j", "MASQUERADE")
	if check.Run() != nil {
		return nil // rule not present — idempotent
	}
	//nolint:gosec // G204: subnet and egressIface are controlled values
	if out, err := exec.Command("iptables", "-t", "nat", "-D", "POSTROUTING",
		"-s", subnet, "-o", egressIface, "-j", "MASQUERADE").CombinedOutput(); err != nil {
		return fmt.Errorf("iptables -D: %w: %s", err, out)
	}
	return nil
}

// EnsureEgressDeny reconciles host-level destination drops for subnet so the
// installed deny set exactly equals denyCIDRs. An empty list removes filtering.
// Check the original destination before Service DNAT, then check the translated
// destination on the forward path before CNI accept rules and MASQUERADE.
func (m *LinuxNetManager) EnsureEgressDeny(_ context.Context, subnet string, denyCIDRs []string) error {
	if len(denyCIDRs) == 0 {
		return m.RemoveEgressDeny(context.Background(), subnet)
	}
	return m.stageEgressDeny(context.Background(), subnet, denyCIDRs, true)
}

// AddEgressDeny tightens a running sandbox's policy. A stale or empty
// observation must never undo a drop that a newer observation installed.
func (m *LinuxNetManager) AddEgressDeny(ctx context.Context, subnet string, denyCIDRs []string) error {
	if len(denyCIDRs) == 0 {
		return nil
	}
	return m.stageEgressDeny(ctx, subnet, denyCIDRs, false)
}

func (m *LinuxNetManager) stageEgressDeny(ctx context.Context, subnet string, denyCIDRs []string, prune bool) error {
	denyCIDRs = dedupCIDRs(denyCIDRs)
	if m.natBackend == "nftables" {
		return ensureEgressDenyNftables(ctx, subnet, denyCIDRs, prune)
	}
	return ensureEgressDenyIptables(ctx, subnet, denyCIDRs, prune)
}

// RemoveEgressDeny removes the per-subnet deny chain and both jump rules.
// Idempotent — no error when nothing exists.
func (m *LinuxNetManager) RemoveEgressDeny(_ context.Context, subnet string) error {
	if m.natBackend == "nftables" {
		return removeEgressDenyNftables(subnet)
	}
	return removeEgressDenyIptables(subnet)
}

// dedupCIDRs returns a stable, de-duplicated copy of cidrs.
func dedupCIDRs(cidrs []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(cidrs))
	for _, c := range cidrs {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// nftSandboxTable and related names isolate sandbox egress policy from other
// nft state, including the imp_nat table used for MASQUERADE.
const (
	nftSandboxTable = "imp_sandbox_fw"
	nftBaseChain    = "forward"
	nftPreChain     = "prerouting"
)

// egressChainName derives the per-subnet chain name for backend.
func egressChainName(backend, subnet string) string {
	replacer := strings.NewReplacer(".", "_", "/", "_")
	prefix := "sb"
	if backend == "iptables" {
		// iptables chain names max 28 chars.
		prefix = "IMP_SB"
	}
	return prefix + "_" + replacer.Replace(subnet)
}

// Both hooks jump to one per-subnet ruleset. Priority -150 precedes dstnat (-100).
func ensureEgressDenyNftables(ctx context.Context, subnet string, denyCIDRs []string, prune bool) error {
	chain := egressChainName("nftables", subnet)
	for _, args := range [][]string{
		{"add", "table", "ip", nftSandboxTable},
		{"add", "chain", "ip", nftSandboxTable, nftPreChain, "{ type filter hook prerouting priority -150; }"},
		{"add", "chain", "ip", nftSandboxTable, nftBaseChain, "{ type filter hook forward priority -10; }"},
		{"add", "chain", "ip", nftSandboxTable, chain},
	} {
		// nft add, unlike create, accepts a table or chain that already exists.
		if out, err := exec.CommandContext(ctx, "nft", args...).CombinedOutput(); err != nil { //nolint:gosec
			return fmt.Errorf("nft %v: %w: %s", args, err, out)
		}
	}

	// Reconcile drop rules inside the per-subnet chain.
	chainOut, err := exec.CommandContext(ctx, "nft", "-a", "list", "chain", "ip", nftSandboxTable, chain).Output() //nolint:gosec
	if err != nil {
		return fmt.Errorf("nft list subnet chain: %w", err)
	}
	existing := nftDropHandles(string(chainOut))
	desired := map[string]bool{}
	for _, cidr := range denyCIDRs {
		desired[cidr] = true
		if existing[cidr] == "" {
			rule := fmt.Sprintf("ip daddr %s counter drop", cidr)
			//nolint:gosec // G204: controlled inputs
			if out, err := exec.CommandContext(ctx, "nft", "add", "rule", "ip", nftSandboxTable, chain, rule).CombinedOutput(); err != nil {
				return fmt.Errorf("nft add drop %s: %w: %s", cidr, err, out)
			}
		}
	}
	for _, hook := range []string{nftPreChain, nftBaseChain} {
		baseOut, err := exec.CommandContext(ctx, "nft", "-a", "list", "chain", "ip", nftSandboxTable, hook).Output() //nolint:gosec
		if err != nil {
			return fmt.Errorf("nft list %s: %w", hook, err)
		}
		if findJumpHandle(string(baseOut), subnet) != "" {
			continue
		}
		jump := fmt.Sprintf("ip saddr %s jump %s", subnet, chain)
		if out, err := exec.CommandContext(ctx, "nft", "add", "rule", "ip", nftSandboxTable, hook, jump).CombinedOutput(); err != nil { //nolint:gosec
			return fmt.Errorf("nft add jump in %s: %w: %s", hook, err, out)
		}
	}
	if !prune {
		return nil
	}
	// Keep the previous drops until both hooks reach the updated chain.
	for target, handle := range existing {
		if !desired[target] {
			//nolint:gosec // G204: handle parsed from nft output
			if out, err := exec.CommandContext(ctx, "nft", "delete", "rule", "ip", nftSandboxTable, chain, "handle", handle).CombinedOutput(); err != nil {
				return fmt.Errorf("nft delete stale drop %s: %w: %s", target, err, out)
			}
		}
	}
	return nil
}

// nft prints an IPv4 /32 as a bare address. Compare it as a CIDR so a second
// reconcile cannot remove a desired metadata or API Service drop as stale.
func nftCIDR(target string) string {
	if ip := net.ParseIP(target); ip != nil && ip.To4() != nil {
		return target + "/32"
	}
	return target
}

// nftDropHandles maps each drop rule's daddr to its rule handle from nft -a output.
func nftDropHandles(output string) map[string]string {
	handles := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, "drop") {
			continue
		}
		fieldsIdx := strings.Index(line, "daddr ")
		handleIdx := strings.Index(line, "# handle ")
		if fieldsIdx < 0 || handleIdx < 0 {
			continue
		}
		rest := strings.Fields(line[fieldsIdx+len("daddr "):])
		handleFields := strings.Fields(line[handleIdx+len("# handle "):])
		if len(rest) > 0 && len(handleFields) > 0 {
			handles[nftCIDR(rest[0])] = handleFields[0]
		}
	}
	return handles
}

// A forward-only installation can exist during upgrades.
func removeEgressDenyNftables(subnet string) error {
	chain := egressChainName("nftables", subnet)
	for _, hook := range []string{nftPreChain, nftBaseChain} {
		baseOut, err := exec.Command("nft", "-a", "list", "chain", "ip", nftSandboxTable, hook).Output() //nolint:gosec
		if err != nil {
			continue
		}
		if handle := findJumpHandle(string(baseOut), subnet); handle != "" {
			if out, err := exec.Command("nft", "delete", "rule", "ip", nftSandboxTable, hook, "handle", handle).CombinedOutput(); err != nil { //nolint:gosec
				return fmt.Errorf("nft remove jump in %s: %w: %s", hook, err, out)
			}
		}
	}
	//nolint:gosec // G204: use the same derived chain name as the install path.
	if err := exec.Command("nft", "list", "chain", "ip", nftSandboxTable, chain).Run(); err != nil {
		return nil
	}
	// Flush and delete in one transaction. A remaining reference must not
	// leave another caller jumping to an empty chain.
	//nolint:gosec // G204: derived subnet chain in the Imp table.
	if out, err := exec.Command("nft", "flush", "chain", "ip", nftSandboxTable, chain,
		";", "delete", "chain", "ip", nftSandboxTable, chain).CombinedOutput(); err != nil {
		return fmt.Errorf("nft remove %s: %w: %s", chain, err, out)
	}
	return nil
}

func findJumpHandle(output, subnet string) string {
	chain := egressChainName("nftables", subnet)
	for _, line := range strings.Split(output, "\n") {
		f := strings.Fields(line)
		if len(f) == 8 && f[0] == "ip" && f[1] == "saddr" && nftCIDR(f[2]) == subnet && f[3] == "jump" && f[4] == chain && f[5] == "#" && f[6] == "handle" {
			return f[7]
		}
	}
	return ""
}

// iptables chains are table-local, so each hook needs its own copy.
type denyHook struct{ table, chain string }

var denyHooks = []denyHook{{"mangle", "PREROUTING"}, {"filter", "FORWARD"}}

func (h denyHook) command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "iptables", append([]string{"-t", h.table}, args...)...) //nolint:gosec
}

func ensureEgressDenyIptables(ctx context.Context, subnet string, denyCIDRs []string, prune bool) error {
	chain := egressChainName("iptables", subnet)
	stale := make([]map[string]bool, len(denyHooks))
	for i, hook := range denyHooks {
		targets, err := hook.stage(ctx, subnet, chain, denyCIDRs)
		if err != nil {
			return fmt.Errorf("iptables %s %s: %w", hook.table, hook.chain, err)
		}
		stale[i] = targets
	}
	if !prune {
		return nil
	}
	// A failure staging FORWARD must not prune the old PREROUTING drops.
	for i, hook := range denyHooks {
		for target := range stale[i] {
			if out, err := hook.command(ctx, "-D", chain, "-d", target, "-j", "DROP").CombinedOutput(); err != nil {
				return fmt.Errorf("iptables %s %s: remove drop %s: %w: %s", hook.table, hook.chain, target, err, out)
			}
		}
	}
	return nil
}

// stage installs missing drops and the jump, returning only obsolete destinations.
func (h denyHook) stage(ctx context.Context, subnet, chain string, denyCIDRs []string) (map[string]bool, error) {
	if err := h.command(ctx, "-L", chain, "-n").Run(); err != nil {
		if out, err := h.command(ctx, "-N", chain).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("create %s: %w: %s", chain, err, out)
		}
	}
	listOut, err := h.command(ctx, "-S", chain).Output()
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", chain, err)
	}
	existing := existingIptDropTargets(string(listOut), chain)
	for _, cidr := range denyCIDRs {
		if existing[cidr] {
			delete(existing, cidr)
			continue
		}
		if out, err := h.command(ctx, "-A", chain, "-d", cidr, "-j", "DROP").CombinedOutput(); err != nil {
			return nil, fmt.Errorf("add drop %s: %w: %s", cidr, err, out)
		}
	}
	if h.command(ctx, "-C", h.chain, "-s", subnet, "-j", chain).Run() != nil {
		if out, err := h.command(ctx, "-I", h.chain, "1", "-s", subnet, "-j", chain).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("install jump: %w: %s", err, out)
		}
	}
	return existing, nil
}

// existingIptDropTargets extracts daddr targets from `iptables -S CHAIN` output.
func existingIptDropTargets(output, chain string) map[string]bool {
	targets := map[string]bool{}
	prefix := "-A " + chain + " "
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) || !strings.Contains(line, "-j DROP") {
			continue
		}
		if idx := strings.Index(line, "-d "); idx >= 0 {
			rest := strings.Fields(line[idx+3:])
			if len(rest) > 0 {
				targets[rest[0]] = true
			}
		}
	}
	return targets
}

func removeEgressDenyIptables(subnet string) error {
	var errs []error
	for _, hook := range denyHooks {
		if err := hook.remove(subnet); err != nil {
			errs = append(errs, fmt.Errorf("iptables %s %s: %w", hook.table, hook.chain, err))
		}
	}
	return errors.Join(errs...)
}

func (h denyHook) remove(subnet string) error {
	ctx := context.Background()
	chain := egressChainName("iptables", subnet)
	if err := h.command(ctx, "-L", chain, "-n").Run(); err != nil {
		return nil
	}
	if h.command(ctx, "-C", h.chain, "-s", subnet, "-j", chain).Run() == nil {
		if out, err := h.command(ctx, "-D", h.chain, "-s", subnet, "-j", chain).CombinedOutput(); err != nil {
			return fmt.Errorf("remove jump: %w: %s", err, out)
		}
	}
	for _, action := range []string{"-F", "-X"} {
		if out, err := h.command(ctx, action, chain).CombinedOutput(); err != nil {
			return fmt.Errorf("%s %s: %w: %s", action, chain, err, out)
		}
	}
	return nil
}

// compile-time assertion
var _ NetManager = (*LinuxNetManager)(nil)
