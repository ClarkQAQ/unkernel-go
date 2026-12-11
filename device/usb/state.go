package usb

import (
	"encoding/json"
	"errors"
)

type portState struct {
	Ports     int   `json:"ports"`
	Connected []int `json:"connected"`
}

func (c *Controller) SaveState(dst map[string]json.RawMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.probed {
		dst["usb"] = json.RawMessage("null")
		return nil
	}
	if len(c.requests) > 0 {
		return errors.New("USB requests pending")
	}
	s := portState{Ports: len(c.ports), Connected: []int{}}
	for i, p := range c.ports {
		if p.backend != nil {
			s.Connected = append(s.Connected, i)
		}
	}
	dst["usb"], _ = json.Marshal(s)
	return nil
}
func (c *Controller) RestoreState(src map[string]json.RawMessage) error {
	b := src["usb"]
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var s portState
	if e := json.Unmarshal(b, &s); e != nil {
		return e
	}
	if s.Ports < 1 || s.Ports > 8 {
		return errors.New("invalid snapshot USB port count")
	}
	for _, i := range s.Connected {
		if i < 0 || i >= s.Ports {
			return errors.New("invalid snapshot USB slot")
		}
	}
	c.mu.Lock()
	if len(c.requests) > 0 {
		c.mu.Unlock()
		return errors.New("USB requests pending")
	}
	for i := s.Ports; i < len(c.ports); i++ {
		if c.ports[i].backend != nil {
			c.mu.Unlock()
			return errors.New("attached USB device outside restored port range")
		}
	}
	if s.Ports < len(c.ports) {
		c.ports = c.ports[:s.Ports]
	} else {
		for len(c.ports) < s.Ports {
			c.ports = append(c.ports, &port{})
		}
	}
	c.probed = true
	for _, i := range s.Connected {
		c.ports[i].events |= 256
		c.changes |= 1 << i
	}
	c.mu.Unlock()
	c.wake()
	return nil
}
