package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const testTopic = "orders"

// newMockCluster starts a single sarama mock broker that serves one topic with
// three partitions, and returns a client connected to it the same way main does.
func newMockCluster(t *testing.T, groups map[string]string, offsets map[string]map[int32]int64) (*sarama.MockBroker, sarama.Client) {
	t.Helper()

	mb := sarama.NewMockBroker(t, 1)
	t.Cleanup(mb.Close)

	listGroups := sarama.NewMockListGroupsResponse(t)
	for group, protocol := range groups {
		listGroups.AddGroup(group, protocol)
	}

	offsetFetch := sarama.NewMockOffsetFetchResponse(t)
	for group, partitions := range offsets {
		for partition, offset := range partitions {
			offsetFetch.SetOffset(group, testTopic, partition, offset, "", sarama.ErrNoError)
		}
	}

	mb.SetHandlerByMap(map[string]sarama.MockResponse{
		// Advertise the APIs the exporter uses, at Kafka 1.0-era versions.
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t).SetApiKeys([]sarama.ApiVersionsResponseKey{
			{ApiKey: 2, MinVersion: 0, MaxVersion: 2},  // ListOffsets
			{ApiKey: 3, MinVersion: 0, MaxVersion: 5},  // Metadata
			{ApiKey: 9, MinVersion: 0, MaxVersion: 3},  // OffsetFetch
			{ApiKey: 16, MinVersion: 0, MaxVersion: 1}, // ListGroups
			{ApiKey: 18, MinVersion: 0, MaxVersion: 1}, // ApiVersions
		}),
		"MetadataRequest": sarama.NewMockMetadataResponse(t).
			SetBroker(mb.Addr(), mb.BrokerID()).
			SetController(mb.BrokerID()).
			SetLeader(testTopic, 0, mb.BrokerID()).
			SetLeader(testTopic, 1, mb.BrokerID()).
			SetLeader(testTopic, 2, mb.BrokerID()),
		// Head (newest) offset of each partition.
		"OffsetRequest": sarama.NewMockOffsetResponse(t).
			SetOffset(testTopic, 0, sarama.OffsetNewest, 125).
			SetOffset(testTopic, 1, sarama.OffsetNewest, 10).
			SetOffset(testTopic, 2, sarama.OffsetNewest, 50),
		"ListGroupsRequest":  listGroups,
		"OffsetFetchRequest": offsetFetch,
	})

	config := sarama.NewConfig()
	config.Version = sarama.V1_0_0_0
	client, err := sarama.NewClient([]string{mb.Addr()}, config)
	if err != nil {
		t.Fatalf("connecting to mock broker: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return mb, client
}

// refreshAll runs one refresh against every broker, as the main loop does.
func refreshAll(t *testing.T, client sarama.Client, groupRegexp *regexp.Regexp) {
	t.Helper()
	for _, broker := range client.Brokers() {
		broker.Open(client.Config())
		if _, err := broker.Connected(); err != nil {
			t.Fatalf("connecting to broker %s: %v", broker.Addr(), err)
		}
		refreshBroker(broker, client, groupRegexp)
	}
}

func resetMetrics(t *testing.T) {
	t.Helper()
	OffsetLag.Reset()
	CurrentOffset.Reset()
	t.Cleanup(func() {
		OffsetLag.Reset()
		CurrentOffset.Reset()
	})
}

// setFlag temporarily overrides a boolean flag for one test.
func setFlag(t *testing.T, flag *bool, value bool) {
	t.Helper()
	old := *flag
	*flag = value
	t.Cleanup(func() { *flag = old })
}

func lag(group string, partition int32) float64 {
	return testutil.ToFloat64(OffsetLag.WithLabelValues(testTopic, group, fmt.Sprint(partition)))
}

func TestRefreshBrokerReportsLag(t *testing.T) {
	resetMetrics(t)
	setFlag(t, enableCurrentOffset, true)

	_, client := newMockCluster(t,
		map[string]string{"billing": "consumer"},
		map[string]map[int32]int64{"billing": {
			0: 40, // 85 behind the head of 125
			1: 10, // caught up
			2: -1, // no committed offset: must not be reported
		}},
	)

	refreshAll(t, client, nil)

	if got := testutil.CollectAndCount(OffsetLag); got != 2 {
		t.Fatalf("want lag reported for 2 partitions, got %d", got)
	}
	if got := lag("billing", 0); got != 85 {
		t.Errorf("partition 0 lag: want 85, got %v", got)
	}
	if got := lag("billing", 1); got != 0 {
		t.Errorf("partition 1 lag: want 0, got %v", got)
	}
	if got := testutil.ToFloat64(CurrentOffset.WithLabelValues(testTopic, "billing", "0")); got != 40 {
		t.Errorf("partition 0 current offset: want 40, got %v", got)
	}
}

func TestRefreshBrokerGroupFilters(t *testing.T) {
	groups := map[string]string{
		"billing":   "consumer",
		"shipping":  "consumer",
		"connector": "connect", // not a consumer protocol
	}
	offsets := map[string]map[int32]int64{
		"billing":   {0: 100},
		"shipping":  {0: 100},
		"connector": {0: 100},
	}

	t.Run("group pattern", func(t *testing.T) {
		resetMetrics(t)
		_, client := newMockCluster(t, groups, offsets)

		refreshAll(t, client, regexp.MustCompile("^bill"))

		if got := testutil.CollectAndCount(OffsetLag); got != 1 {
			t.Fatalf("want only the billing group reported, got %d series", got)
		}
		if got := lag("billing", 0); got != 25 {
			t.Errorf("billing lag: want 25, got %v", got)
		}
	})

	t.Run("active only", func(t *testing.T) {
		resetMetrics(t)
		setFlag(t, activeOnly, true)
		_, client := newMockCluster(t, groups, offsets)

		refreshAll(t, client, nil)

		if got := testutil.CollectAndCount(OffsetLag); got != 2 {
			t.Fatalf("want the 2 consumer groups reported, got %d series", got)
		}
		// DeleteLabelValues reports whether the series existed.
		if OffsetLag.DeleteLabelValues(testTopic, "connector", "0") {
			t.Error("non-consumer group was reported")
		}
	})
}

func TestMetricsEndpoint(t *testing.T) {
	resetMetrics(t)
	OffsetLag.WithLabelValues(testTopic, "billing", "0").Set(7)

	// Find a free port for the listener.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	srv := prometheusListen(addr)
	t.Cleanup(func() { srv.Close() })

	var resp *http.Response
	for deadline := time.Now().Add(5 * time.Second); ; {
		resp, err = http.Get("http://" + addr + "/metrics")
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics: want status 200, got %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`kafka_consumer_group_lag{group="billing",partition="0",topic="orders"} 7`,
		"kafka_consumer_group_lag_lookup_duration_seconds_bucket",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics output is missing %q", want)
		}
	}
}
