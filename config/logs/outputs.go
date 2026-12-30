//go:build !no_logs

package logs

import (
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"flashcat.cloud/categraf/logs/processor/pipeline"
)

const DeliveryBudget = 64 << 20

var outputName = regexp.MustCompile("^[a-z][a-z0-9_]{0,31}$")

// KafkaOutput deliberately contains no embedded producer configuration.
// Each additional destination must supply its own security settings.
type KafkaOutput struct {
	SendTo           string   `json:"send_to"`
	AllowedTopics    []string `json:"allowed_topics"`
	SendWithTLS      bool     `json:"send_with_tls"`
	TLSCA            string   `json:"tls_ca"`
	TLSCert          string   `json:"tls_cert"`
	TLSKey           string   `json:"tls_key"`
	TLSKeyPwd        string   `json:"tls_key_pwd"`
	ServerName       string   `json:"tls_server_name"`
	SaslEnable       bool     `json:"sasl_enable"`
	SaslUser         string   `json:"sasl_user"`
	SaslPassword     string   `json:"sasl_password"`
	SaslMechanism    string   `json:"sasl_mechanism"`
	SaslVersion      int16    `json:"sasl_version"`
	SaslHandshake    bool     `json:"sasl_handshake"`
	SaslAuthIdentity string   `json:"sasl_auth_identity"`
}

type OutputRegistry struct {
	defaultTopic string
	policies     []pipeline.OutputPolicy
	Additional   []KafkaOutput
}

func (r *OutputRegistry) Names(mask uint8) []string {
	var names []string
	for i, output := range r.policies {
		if mask&(1<<i) != 0 {
			names = append(names, output.Name)
		}
	}
	return names
}

func brokersUnique(addresses string, seen map[string]bool) bool {
	for _, address := range strings.Split(addresses, ",") {
		host, port, err := net.SplitHostPort(address)
		n, portErr := strconv.ParseUint(port, 10, 16)
		host = strings.TrimSuffix(strings.ToLower(host), ".")
		if err != nil || portErr != nil || n == 0 || host == "" || strings.ContainsAny(host, " \t\r\n/@") {
			return false
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			host = ip.Unmap().String()
		}
		key := net.JoinHostPort(host, strconv.Itoa(int(n)))
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func parseOutput(spec pipeline.Spec) (KafkaOutput, bool) {
	o := KafkaOutput{SaslHandshake: true, SaslMechanism: "PLAIN", SaslVersion: 1}
	// Match exact key spelling even though encoding/json folds case.
	fields := reflect.VisibleFields(reflect.TypeOf(o))
	for k, v := range spec {
		if v == nil || !slices.ContainsFunc(fields, func(f reflect.StructField) bool { return f.Tag.Get("json") == k }) {
			return o, false
		}
	}
	data, err := json.Marshal(spec)
	if err != nil || json.Unmarshal(data, &o) != nil || len(o.AllowedTopics) == 0 {
		return o, false
	}
	for k := range spec {
		if strings.HasPrefix(k, "tls_") && !o.SendWithTLS || strings.HasPrefix(k, "sasl_") && k != "sasl_enable" && !o.SaslEnable {
			return o, false
		}
	}
	if (o.TLSCert == "") != (o.TLSKey == "") || o.TLSKeyPwd != "" && o.TLSKey == "" {
		return o, false
	}
	if o.SaslEnable && (o.SaslUser == "" || o.SaslPassword == "" || !slices.Contains([]string{"PLAIN", "SCRAM-SHA-256", "SCRAM-SHA-512"}, o.SaslMechanism) || o.SaslVersion < 0 || o.SaslVersion > 1) {
		return o, false
	}
	return o, true
}

func NewOutputRegistry(specs map[string]pipeline.Spec, main, topic string) (*OutputRegistry, error) {
	seen := make(map[string]bool)
	if len(specs) > 7 || !brokersUnique(main, seen) {
		return nil, errors.New("invalid main broker list or more than seven additional outputs")
	}
	r := &OutputRegistry{defaultTopic: topic, policies: []pipeline.OutputPolicy{{Name: "main"}}}
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		o, ok := parseOutput(specs[name])
		if !ok || !outputName.MatchString(name) || name == "main" || !brokersUnique(o.SendTo, seen) {
			return nil, errors.New("invalid Kafka output name, settings or overlapping broker addresses")
		}
		topics := make(pipeline.TopicSet)
		for _, t := range o.AllowedTopics {
			if t == "" || t != strings.TrimSpace(t) || topics[t] {
				return nil, errors.New("invalid output allowed_topics")
			}
			topics[t] = true
		}
		r.policies = append(r.policies, pipeline.OutputPolicy{Name: name, Topics: topics})
		r.Additional = append(r.Additional, o)
	}
	return r, nil
}
