package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go"
)

func updateSelfDDNS() {
	logger := componentLogger("ddns")
	if CFAPIToken == "" || CFZoneID == "" {
		logger.Warn("skipping self DDNS update because Cloudflare credentials are not configured")
		return
	}

	ip, err := getGCEExternalIP()
	if err != nil {
		logger.Error("failed to fetch GCE external IP", "err", err)
		return
	}

	api, err := cloudflare.NewWithAPIToken(CFAPIToken)
	if err != nil {
		logger.Error("failed to initialize Cloudflare client", "err", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	records, _, err := api.ListDNSRecords(ctx, cloudflare.ZoneIdentifier(CFZoneID), cloudflare.ListDNSRecordsParams{
		Name: "alwaysfree.krmtn.org",
		Type: "A",
	})
	if err != nil {
		logger.Error("failed to list DNS records", "record", "alwaysfree.krmtn.org", "err", err)
		return
	}

	proxied := true
	if len(records) > 0 {
		if records[0].Content == ip {
			logger.Info("self DDNS record already up to date", "record", "alwaysfree.krmtn.org", "ip", ip)
			return
		}
		_, err = api.UpdateDNSRecord(ctx, cloudflare.ZoneIdentifier(CFZoneID), cloudflare.UpdateDNSRecordParams{
			ID:      records[0].ID,
			Type:    "A",
			Name:    "alwaysfree.krmtn.org",
			Content: ip,
			Proxied: &proxied,
		})
		if err != nil {
			logger.Error("failed to update self DDNS record", "record", "alwaysfree.krmtn.org", "ip", ip, "err", err)
			return
		}
	} else {
		_, err = api.CreateDNSRecord(ctx, cloudflare.ZoneIdentifier(CFZoneID), cloudflare.CreateDNSRecordParams{
			Type:    "A",
			Name:    "alwaysfree.krmtn.org",
			Content: ip,
			Proxied: &proxied,
		})
		if err != nil {
			logger.Error("failed to create self DDNS record", "record", "alwaysfree.krmtn.org", "ip", ip, "err", err)
			return
		}
	}
	logger.Info("self DDNS record updated", "record", "alwaysfree.krmtn.org", "ip", ip, "proxied", true)
}

const MinecraftDNSTTL = 60

// Bedrock uses UDP 19132 (and NetherNet TCP 19132), which Cloudflare proxy does not forward on standard plans; Proxied=false routes traffic directly to the ephemeral IP.
// Explicitly set TTL=60 (Cloudflare's minimum non-Enterprise TTL for DNS-only records) instead of Auto (300s) to minimize stale client DNS caches (e.g., Windows Dnscache) after IP changes.
func updateMinecraftDNS(ip string) error {
	if CFAPIToken == "" || CFZoneID == "" {
		return nil
	}

	api, err := cloudflare.NewWithAPIToken(CFAPIToken)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return updateMinecraftDNSWithAPI(ctx, api, CFZoneID, ip)
}

func updateMinecraftDNSWithAPI(ctx context.Context, api *cloudflare.API, zoneID, ip string) error {
	records, _, err := api.ListDNSRecords(ctx, cloudflare.ZoneIdentifier(zoneID), cloudflare.ListDNSRecordsParams{
		Name: "minecraft.krmtn.org",
		Type: "A",
	})
	if err != nil {
		return err
	}

	proxied := false
	if len(records) > 0 {
		isUnproxied := records[0].Proxied == nil || !*records[0].Proxied
		if records[0].Content == ip && records[0].TTL == MinecraftDNSTTL && isUnproxied {
			return nil
		}
		_, err = api.UpdateDNSRecord(ctx, cloudflare.ZoneIdentifier(zoneID), cloudflare.UpdateDNSRecordParams{
			ID:      records[0].ID,
			Type:    "A",
			Name:    "minecraft.krmtn.org",
			Content: ip,
			TTL:     MinecraftDNSTTL,
			Proxied: &proxied,
		})
		return err
	}

	_, err = api.CreateDNSRecord(ctx, cloudflare.ZoneIdentifier(zoneID), cloudflare.CreateDNSRecordParams{
		Type:    "A",
		Name:    "minecraft.krmtn.org",
		Content: ip,
		TTL:     MinecraftDNSTTL,
		Proxied: &proxied,
	})
	return err
}

// Wait for public DNS resolvers to observe the new IP before notifying players, preventing connection failures caused by negative caching.
func waitForDNSPropagation(expectedIP string, maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 2 * time.Second}
			return d.DialContext(ctx, "udp", "1.1.1.1:53")
		},
	}

	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ips, err := r.LookupHost(ctx, "minecraft.krmtn.org")
		cancel()

		if err == nil {
			for _, ip := range ips {
				if ip == expectedIP {
					return true
				}
			}
		}
		time.Sleep(3 * time.Second)
	}
	return false
}

func getGCEExternalIP() (string, error) {
	req, err := http.NewRequest("GET", "http://metadata.google.internal/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(body)), nil
}
