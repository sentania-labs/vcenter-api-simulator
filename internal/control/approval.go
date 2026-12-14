package control

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// An approval is the operator's yes to one specific change that removes
// things. It is issued with the box that asks, and it is good once, for
// that console session, that task with those values, that time (or none),
// that scheduled entry (or none) and that inventory. Anything else, or a
// second use, or one that has expired, is not a yes: the box is shown again.
const approvalLife = 10 * time.Minute

type approval struct {
	session string
	kind    string
	params  string
	at      int64 // unix nanoseconds of the time it was approved for; 0 for right away
	sched   int   // scheduled entry, or 0
	scope   string
	expires time.Time
}

// paramsKey is the values of a change with their spelling removed.
func paramsKey(raw json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		b.Reset()
		b.Write(raw)
	}
	h := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(h[:])
}

func atKey(at *time.Time) int64 {
	if at == nil {
		return 0
	}
	return at.UTC().UnixNano()
}

// issue records an approval and returns its token. c.mu is held.
func (c *Controller) issue(a approval) string {
	now := c.now()
	for k, v := range c.approvals {
		if now.After(v.expires) {
			delete(c.approvals, k)
		}
	}
	if c.approvals == nil || len(c.approvals) >= 64 {
		c.approvals = map[string]approval{}
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	tok := hex.EncodeToString(b[:])
	a.expires = now.Add(approvalLife)
	c.approvals[tok] = a
	return tok
}

// redeem uses up a token and says whether it covered exactly a. A token is
// spent by the attempt, right or wrong. c.mu is held.
func (c *Controller) redeem(tok string, a approval) bool {
	have, ok := c.approvals[tok]
	if !ok {
		return false
	}
	delete(c.approvals, tok)
	a.expires = have.expires
	return have == a && !c.now().After(have.expires)
}

// ask is the box to show, with an approval for what it describes.
func (c *Controller) ask(cf *Confirm, a approval, extra string) *Confirm {
	out := *cf
	out.Body = append([]string(nil), cf.Body...)
	if extra != "" {
		out.Body = append(out.Body, extra)
	}
	out.Approval = c.issue(a)
	return &out
}

// scopeOf fingerprints what a change that replaces everything would remove:
// every cluster, host and datastore by identity, and how many VMs. Two
// inventories with the same fingerprint are the same inventory.
func scopeOf(c *Controller) string {
	r := c.applied()
	var parts []string
	for _, ref := range r.sim.Clusters {
		k := ref.Cluster
		hosts := make([]string, 0, len(k.Hosts))
		for i, h := range k.Hosts {
			hosts = append(hosts, fmt.Sprintf("%s/%s/%s", h.Key, ref.Hosts[i].Value, h.NodeUUID))
		}
		sort.Strings(hosts)
		parts = append(parts, fmt.Sprintf("%s|%s|%s|%d|%s", k.Key, ref.Ref.Value, k.VsanUUID, len(k.LiveVMs()), strings.Join(hosts, ",")))
	}
	sort.Strings(parts)
	var stores []string
	for _, dc := range r.sc.Datacenters {
		for _, n := range dc.NFS {
			stores = append(stores, fmt.Sprintf("%s/%+v", dc.Name, n))
		}
		for _, st := range dc.ISCSI {
			stores = append(stores, fmt.Sprintf("%s/%+v", dc.Name, st))
		}
	}
	sort.Strings(stores)
	h := sha256.Sum256([]byte(r.sc.Seed + "\n" + strings.Join(parts, "\n") + "\n" + strings.Join(stores, "\n")))
	return hex.EncodeToString(h[:])
}
