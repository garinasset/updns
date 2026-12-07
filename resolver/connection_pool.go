package resolver

import (
	"sync"
	"time"

	"github.com/miekg/dns"
)

const (
	maxIdleDNSConnections = 64
	maxIdlePerDNSUpstream = 4
	dnsIdleTimeout        = 30 * time.Second
	maxUDPConnectionUses  = 32
)

type dnsPoolKey struct {
	network string
	address string
}

type pooledDNSConn struct {
	conn        *dns.Conn
	key         dnsPoolKey
	created     time.Time
	ids         [maxUDPConnectionUses]uint16
	uses        int
	timer       *time.Timer
	idleVersion uint64
	close       func()
}

type dnsConnectionPool struct {
	mu         sync.Mutex
	idle       map[dnsPoolKey][]*pooledDNSConn
	count      int
	generation uint64
}

func (r *Resolver) CloseIdleConnections() {
	r.httpClient.CloseIdleConnections()
	r.dnsPool.closeIdle()
}

func (p *dnsConnectionPool) take(key dnsPoolKey, id uint16) (*pooledDNSConn, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	generation := p.generation
	list := p.idle[key]
	for len(list) > 0 {
		c := list[len(list)-1]
		list = list[:len(list)-1]
		p.count--
		c.timer.Stop()
		c.idleVersion++
		if key.network == "udp" {
			used := time.Since(c.created) >= dnsIdleTimeout || c.uses >= len(c.ids)
			for i := 0; i < c.uses && !used; i++ {
				used = c.ids[i] == id
			}
			if used {
				c.close()
				continue
			}
		}
		if len(list) == 0 {
			delete(p.idle, key)
		} else {
			p.idle[key] = list
		}
		return c, generation
	}
	delete(p.idle, key)
	return nil, generation
}

func (p *dnsConnectionPool) put(c *pooledDNSConn, generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation || p.count >= maxIdleDNSConnections ||
		len(p.idle[c.key]) >= maxIdlePerDNSUpstream ||
		c.key.network == "udp" && (c.uses >= len(c.ids) || time.Since(c.created) >= dnsIdleTimeout) {
		c.close()
		return
	}
	if p.idle == nil {
		p.idle = make(map[dnsPoolKey][]*pooledDNSConn)
	}
	p.idle[c.key] = append(p.idle[c.key], c)
	p.count++
	c.idleVersion++
	version := c.idleVersion
	idleTimeout := dnsIdleTimeout
	if c.key.network == "udp" {
		idleTimeout = time.Until(c.created.Add(dnsIdleTimeout))
	}
	c.timer = time.AfterFunc(idleTimeout, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if c.idleVersion != version {
			return
		}
		list := p.idle[c.key]
		for i, item := range list {
			if item == c {
				list = append(list[:i], list[i+1:]...)
				p.count--
				if len(list) == 0 {
					delete(p.idle, c.key)
				} else {
					p.idle[c.key] = list
				}
				c.close()
				return
			}
		}
	})
}

func (p *dnsConnectionPool) closeIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	for _, list := range p.idle {
		for _, c := range list {
			c.timer.Stop()
			c.close()
		}
	}
	p.idle = nil
	p.count = 0
}
