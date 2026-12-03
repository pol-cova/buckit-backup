package buckit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

type Policy struct {
	Last       int `yaml:"keep_last,omitempty"`
	Daily      int `yaml:"daily,omitempty"`
	Weekly     int `yaml:"weekly,omitempty"`
	Monthly    int `yaml:"monthly,omitempty"`
	MaxAgeDays int `yaml:"max_age_days,omitempty"`
}

func (p Policy) valid() error {
	for _, n := range []int{p.Last, p.Daily, p.Weekly, p.Monthly, p.MaxAgeDays} {
		if n < 0 || n > 36500 {
			return errors.New("retention values must be between 0 and 36500")
		}
	}
	return nil
}

func (p Policy) expired(list []Manifest, now time.Time) []Manifest {
	if p == (Policy{}) || len(list) < 2 {
		return nil
	}
	type buckets struct {
		seen map[string]bool
		n    int
	}
	daily := buckets{map[string]bool{}, p.Daily}
	weekly := buckets{map[string]bool{}, p.Weekly}
	monthly := buckets{map[string]bool{}, p.Monthly}
	keep := func(b buckets, label string) bool {
		if b.n == 0 || len(b.seen) >= b.n || b.seen[label] {
			return false
		}
		b.seen[label] = true
		return true
	}
	cutoff := now.AddDate(0, 0, -p.MaxAgeDays)
	rolling := p.Last != 0 || p.Daily != 0 || p.Weekly != 0 || p.Monthly != 0
	var expired []Manifest
	for i, m := range list {
		created := m.Timestamp.UTC()
		if i != 0 && p.MaxAgeDays != 0 && created.Before(cutoff) {
			expired = append(expired, m)
			continue
		}
		y, w := created.ISOWeek()
		d := keep(daily, created.Format("2006-01-02"))
		wk := keep(weekly, fmt.Sprintf("%d-%02d", y, w))
		mo := keep(monthly, created.Format("2006-01"))
		if i != 0 && rolling && !(i < p.Last || d || wk || mo) {
			expired = append(expired, m)
		}
	}
	return expired
}

func prune(ctx context.Context, target Target, s Settings, dry bool, out io.Writer) error {
	if err := s.Retention.valid(); err != nil {
		return err
	}
	if s.Retention == (Policy{}) {
		return nil
	}
	all, err := manifests(ctx, target, s.Job)
	if err != nil {
		return err
	}
	expired := s.Retention.expired(all, time.Now().UTC())
	if len(expired) == 0 {
		return nil
	}
	var newestGood string
	for _, m := range all {
		if storedIntegrity(ctx, target, m) {
			newestGood = m.ID
			break
		}
	}
	if newestGood == "" {
		return errors.New("retention refused: no stored backup matches its manifest")
	}
	for _, m := range expired {
		if m.ID == newestGood {
			continue
		}
		if dry {
			fmt.Fprintln(out, "Would expire", m.ID)
			continue
		}
		if err := target.Delete(ctx, m.key()); err != nil {
			return err
		}
		if err := target.Delete(ctx, m.marker()); err != nil {
			return err
		}
		fmt.Fprintln(out, "Expired", m.ID)
	}
	return nil
}

func storedIntegrity(ctx context.Context, target Target, m Manifest) bool {
	r, err := target.Open(ctx, m.key())
	if err != nil {
		return false
	}
	defer r.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(r, m.Size+1))
	return err == nil && n == m.Size && hex.EncodeToString(hash.Sum(nil)) == m.SHA256
}
