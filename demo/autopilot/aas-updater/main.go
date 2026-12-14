// aas-updater: Pulsar function that mirrors production-line simulator events into
// their BaSyx submodels (one PATCH per element, values as strings) and, once BaSyx
// has acked every update, forwards the event to the Autopilot ingest API.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/apache/pulsar-client-go/pulsar"
	"github.com/apache/pulsar/pulsar-function-go/pf"
)

var httpClient = &http.Client{Timeout: 10 * time.Second}

// submodelId -> idShortPaths it contains, fetched once per submodel.
var (
	pathsMu    sync.Mutex
	pathsCache = map[string]map[string]bool{}
)

type simMessage struct {
	Topic       string      `json:"topic"`
	PublishedAt string      `json:"published_at"`
	TimestampMs json.Number `json:"timestamp_ms"`
	Event       struct {
		CaseID     string                     `json:"case_id"`
		Activity   string                     `json:"activity"`
		Machine    string                     `json:"machine"`
		TsStart    string                     `json:"ts_start"`
		TsEnd      string                     `json:"ts_end"`
		DurationMs json.Number                `json:"duration_ms"`
		Attributes map[string]json.RawMessage `json:"attributes"`
	} `json:"event"`
}

// toValues flattens a simulator message into idShortPath -> string value.
// Attributes map snake_case -> PascalCase (n_good -> NGood); numbers keep their exact text.
func toValues(m simMessage) map[string]string {
	e := m.Event
	out := map[string]string{
		"TimestampMs":                m.TimestampMs.String(),
		"PublishedAt":                m.PublishedAt,
		"Machine":                    e.Machine,
		"ProcessEventLog.CaseId":     e.CaseID,
		"ProcessEventLog.Activity":   e.Activity,
		"ProcessEventLog.TsStart":    e.TsStart,
		"ProcessEventLog.TsEnd":      e.TsEnd,
		"ProcessEventLog.DurationMs": e.DurationMs.String(),
	}
	for k, raw := range e.Attributes {
		var s string
		if json.Unmarshal(raw, &s) != nil { // not a string: number/bool, keep raw text
			s = string(raw)
		}
		out[pascal(k)] = s
	}
	for k, v := range out {
		if v == "" || v == "null" {
			delete(out, k)
		}
	}
	return out
}

func pascal(snake string) string {
	parts := strings.Split(snake, "_")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "")
}

// errorRecord is published to userConfig.errorTopic for every message that did not make it
// through BaSyx and Autopilot, with the original message so it can be inspected or replayed.
type errorRecord struct {
	Stage       string            `json:"stage"` // parse | mapping | basyx | autopilot
	SourceTopic string            `json:"source_topic"`
	CaseID      string            `json:"case_id,omitempty"`
	SubmodelID  string            `json:"submodel_id,omitempty"`
	Errors      map[string]string `json:"errors"`        // idShortPath / endpoint -> error
	Updated     int               `json:"basyx_updated"` // elements BaSyx acked before the failure
	FailedAt    string            `json:"failed_at"`
	Message     interface{}       `json:"message"`
}

// Handle never returns an error for a bad message: this SDK nacks it and stops the instance
// (log.Fatal), so one BaSyx outage would crash-loop the function. Failures go to errorTopic instead
// and the input is acked. Only a broken function config or an unreachable error topic fail hard.
func Handle(ctx context.Context, input []byte) error {
	fc, ok := pf.FromContext(ctx)
	if !ok {
		return fmt.Errorf("no function context")
	}
	baseURL, _ := fc.GetUserConfValue("basyxUrl").(string)
	autopilotURL, _ := fc.GetUserConfValue("autopilotUrl").(string)
	errorTopic, _ := fc.GetUserConfValue("errorTopic").(string)
	submodels, _ := fc.GetUserConfValue("submodels").(map[string]interface{})
	caseIDElements, _ := fc.GetUserConfValue("caseIdElement").(map[string]interface{})
	if baseURL == "" || autopilotURL == "" || errorTopic == "" || submodels == nil {
		return fmt.Errorf("userConfig.basyxUrl / autopilotUrl / errorTopic / submodels missing")
	}

	var msg simMessage
	rec := errorRecord{SourceTopic: fc.GetCurrentRecord().Topic(), Errors: map[string]string{}, Message: string(input)}
	if json.Valid(input) {
		rec.Message = json.RawMessage(input)
	}
	fail := func(stage string) error {
		rec.Stage, rec.FailedAt = stage, time.Now().UTC().Format(time.RFC3339Nano)
		fmt.Printf("[ERROR] %s %s failed at %s: %v -> %s\n", msg.Topic, msg.Event.CaseID, stage, rec.Errors, errorTopic)
		b, _ := json.Marshal(rec)
		producer, err := fc.NewOutputMessageWithError(errorTopic)
		if err == nil {
			_, err = producer.Send(ctx, &pulsar.ProducerMessage{Payload: b, Key: msg.Topic})
		}
		if err != nil {
			return fmt.Errorf("publish to %s: %w", errorTopic, err) // nack + restart: retried, never lost
		}
		return nil
	}

	if err := json.Unmarshal(input, &msg); err != nil {
		rec.Errors["message"] = err.Error()
		return fail("parse")
	}
	rec.CaseID = msg.Event.CaseID
	submodelID, _ := submodels[msg.Topic].(string)
	if submodelID == "" {
		rec.Errors["topic"] = fmt.Sprintf("no submodel mapped for topic %q", msg.Topic)
		return fail("mapping")
	}
	rec.SubmodelID = submodelID
	smURL := strings.TrimRight(baseURL, "/") + "/submodels/" + base64.RawURLEncoding.EncodeToString([]byte(submodelID))

	paths, err := submodelPaths(smURL, submodelID)
	if err != nil {
		rec.Errors["submodel"] = err.Error()
		return fail("basyx")
	}

	values := toValues(msg)
	// some machines carry their own id as case_id (load-pallets: PLT-xxxxx); "---" = idle cycle
	if el, _ := caseIDElements[msg.Topic].(string); el != "" && msg.Event.CaseID != "" && msg.Event.CaseID != "---" {
		values[el] = msg.Event.CaseID
	}

	updated, skipped, failed := 0, 0, 0
	for path, value := range values {
		if !paths[path] {
			skipped++
			continue
		}
		if err := patch(smURL+"/submodel-elements/"+path+"/$value", value); err != nil {
			rec.Errors[path] = err.Error()
			failed++
			continue
		}
		updated++
	}
	rec.Updated = updated
	fmt.Printf("[INFO] %s %s -> %s: %d updated, %d skipped, %d failed\n", msg.Topic, msg.Event.CaseID, submodelID, updated, skipped, failed)
	if failed > 0 {
		return fail("basyx") // no BaSyx ack for every element: Autopilot is not called
	}

	// every PATCH was acked by BaSyx: hand the event to Autopilot
	endpoint, body := toAutopilot(msg)
	if endpoint == "" {
		return nil // camera/smartwatch/labeler: Autopilot has no ingest for them
	}
	if err := postJSON(strings.TrimRight(autopilotURL, "/")+endpoint, body); err != nil {
		rec.Errors[endpoint] = err.Error()
		return fail("autopilot")
	}
	fmt.Printf("[INFO] %s %s -> autopilot %s\n", msg.Topic, msg.Event.CaseID, endpoint)
	return nil
}

// Loader queue sizes are only reported by the robot (ready_packages = load queue,
// ready_pallets = pallet queue); remembered here for the loader payloads.
var (
	queuesMu               sync.Mutex
	loadQueue, palletQueue json.RawMessage
)

// toAutopilot builds the payload the Autopilot flows read (same shape the simulator used to POST directly).
func toAutopilot(m simMessage) (string, map[string]interface{}) {
	e := m.Event
	a := func(k string) json.RawMessage { return e.Attributes[k] } // missing -> null
	queuesMu.Lock()
	defer queuesMu.Unlock()
	switch m.Topic {
	case "robot":
		loadQueue, palletQueue = a("ready_packages"), a("ready_pallets")
		return "/robot", map[string]interface{}{
			"machine": "Robot", "status": a("machine_status"), "producing_status": a("machine_status"),
			"robot_speed": a("robot_speed"), "produced_quality_pct": a("produced_quality_pct"),
			"q_in": a("ready_packages"), "q_pallet": a("ready_pallets"), "q_out": a("prepared_packages"),
			"duration_ms": e.DurationMs, "ts": m.PublishedAt,
		}
	case "load-package":
		return "/package", map[string]interface{}{
			"machine": "LoadPackage", "status": a("machine_status"), "producing_status": a("machine_status"),
			"charger_speed": a("charger_speed"), "ready_packages": a("remaining_packages"),
			"q_load_out_size": loadQueue, "duration_ms": e.DurationMs, "ts": m.PublishedAt,
		}
	case "load-pallets":
		return "/pallet", map[string]interface{}{
			"machine": "LoadPallets", "status": a("machine_status"), "producing_status": a("machine_status"),
			"pallet_speed": a("pallet_speed"), "ready_pallets": a("ready_pallets"),
			"q_pallet_out_size": palletQueue, "duration_ms": e.DurationMs, "ts": m.PublishedAt,
		}
	case "pick-area":
		return "/good_area", map[string]interface{}{
			"machine": "GoodArea", "package_id": e.CaseID, "n_good": a("n_good"), "ts": e.TsEnd,
			"full_package": map[string]interface{}{"package_id": e.CaseID, "outcome": a("outcome")},
		}
	case "scrap-area":
		return "/scrap_area", map[string]interface{}{
			"machine": "ScrapArea", "package_id": e.CaseID, "n_scrap": a("n_scrap"), "scrap_reason": a("scrap_reason"), "ts": e.TsEnd,
			"full_package": map[string]interface{}{"package_id": e.CaseID, "outcome": a("outcome"), "scrap_reason": a("scrap_reason")},
		}
	}
	return "", nil
}

func postJSON(url string, body interface{}) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := httpClient.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rb, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, rb)
	}
	return nil
}

// submodelPaths returns the dotted idShortPaths of a submodel, read from its value-only view.
func submodelPaths(smURL, submodelID string) (map[string]bool, error) {
	pathsMu.Lock()
	defer pathsMu.Unlock()
	if p, ok := pathsCache[submodelID]; ok {
		return p, nil
	}
	resp, err := httpClient.Get(smURL + "/$value")
	if err != nil {
		return nil, fmt.Errorf("get submodel %s: %w", submodelID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get submodel %s: status %d: %s", submodelID, resp.StatusCode, body)
	}
	var tree map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&tree); err != nil {
		return nil, fmt.Errorf("decode submodel %s: %w", submodelID, err)
	}
	paths := map[string]bool{}
	collectPaths(tree, "", paths)
	pathsCache[submodelID] = paths
	return paths, nil
}

func collectPaths(tree map[string]interface{}, prefix string, out map[string]bool) {
	for k, v := range tree {
		if child, ok := v.(map[string]interface{}); ok {
			collectPaths(child, prefix+k+".", out)
		} else {
			out[prefix+k] = true
		}
	}
}

// patch sets one element; this BaSyx only accepts the value as a JSON string.
func patch(url, value string) error {
	body, _ := json.Marshal(value)
	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, b)
	}
	return nil
}

func main() {
	pf.Start(Handle)
}
