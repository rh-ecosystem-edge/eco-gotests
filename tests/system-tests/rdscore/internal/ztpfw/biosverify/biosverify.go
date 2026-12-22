// Package biosverify reads the BIOS settings under test directly from the worker's BMC.
package biosverify

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/stmcginnis/gofish"
)

// GetBiosAttributes returns the current Redfish values of the requested keys, failing
// if any are absent. The system named in the worker's bmcAddress is selected; a host
// without a named system is accepted only when the BMC exposes exactly one system.
func GetBiosAttributes(bmcHost, system, username, password string, keys map[string]string) (map[string]string, error) {
	const timeout = 2 * time.Minute

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	client, err := gofish.ConnectContext(ctx, gofish.ClientConfig{
		Endpoint: "https://" + bmcHost,
		Username: username,
		Password: password,
		Insecure: true,
		// Logout may use a fresh background context if the read deadline has expired.
		HTTPClient: &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the Redfish endpoint %s: %w", bmcHost, err)
	}

	defer client.Logout()

	systems, err := client.Service.Systems()
	if err != nil {
		return nil, fmt.Errorf("failed to list Redfish systems on %s: %w", bmcHost, err)
	}

	if len(systems) == 0 {
		return nil, fmt.Errorf("no Redfish systems found on %s", bmcHost)
	}

	selected := -1

	if system != "" {
		for index := range systems {
			if systems[index].ID == system {
				selected = index

				break
			}
		}

		if selected < 0 {
			return nil, fmt.Errorf("the Redfish system %s named by bmcAddress was not found on %s", system, bmcHost)
		}
	} else {
		if len(systems) != 1 {
			return nil, fmt.Errorf(
				"BMC %s exposes %d Redfish systems; the worker's bmcAddress must name one", bmcHost, len(systems))
		}

		selected = 0
	}

	bios, err := systems[selected].Bios()
	if err != nil {
		return nil, fmt.Errorf("failed to read the Bios resource on %s: %w", bmcHost, err)
	}

	attributes := make(map[string]string, len(keys))
	for key := range keys {
		value, ok := bios.Attributes[key]
		if !ok || value == nil {
			return nil, fmt.Errorf("BIOS attribute %s missing on %s", key, bmcHost)
		}

		attributes[key] = fmt.Sprintf("%v", value)
	}

	return attributes, nil
}
