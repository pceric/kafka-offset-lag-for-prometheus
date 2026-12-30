package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"log"
	"math"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/IBM/sarama"
	"github.com/kouhin/envflag"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	activeOnly          = flag.Bool("active-only", false, "Show only consumers with an active consumer protocol.")
	kafkaBrokers        = flag.String("kafka-brokers", "localhost:9092", "Comma separated list of kafka brokers.")
	prometheusAddr      = flag.String("prometheus-addr", ":7979", "Prometheus listen interface and port.")
	refreshInt          = flag.Int("refresh-interval", 15, "Time between offset refreshes in seconds.")
	saslUser            = flag.String("sasl-user", "", "SASL username.")
	saslPass            = flag.String("sasl-pass", "", "SASL password.")
	debug               = flag.Bool("debug", false, "Enable debug output.")
	algorithm           = flag.String("algorithm", "", "The SASL algorithm sha256 or sha512 as mechanism")
	enableCurrentOffset = flag.Bool("enable-current-offset", false, "Enables metrics for current offset of a consumer group")
	enableNewAPI        = flag.Bool("enable-new-api", false, "Deprecated: no effect. The Kafka v1.0+ API is always used.")
	groupPattern        = flag.String("group-pattern", "", "Regular expression to filter consumer groups")
	certFile            = flag.String("certificate", "", "The optional certificate file for client authentication")
	keyFile             = flag.String("key", "", "The optional key file for client authentication")
	caFile              = flag.String("ca", "", "The optional CA file used to verify the broker certificate (replaces the system root CAs)")
	skipVerifySSL       = flag.Bool("skip-verify", false, "Skip verification of the broker certificate chain (insecure)")
	useTLS              = flag.Bool("tls", false, "Use TLS to communicate with the cluster")
)

// parseFlags reads options from the command line and environment. It is
// called from main rather than init so that `go test` can run.
func parseFlags() {
	envflag.SetMinLength(2)
	if err := envflag.Parse(); err != nil {
		log.Fatal(err)
	}
	if *debug {
		sarama.Logger = log.New(os.Stdout, "[Sarama] ", log.LstdFlags)
	}
	if *enableNewAPI {
		log.Print("ENABLE_NEW_API / -enable-new-api is deprecated and has no effect: the Kafka v1.0+ API is always used.")
	}
}

func createTLSConfiguration() (t *tls.Config) {
	t = &tls.Config{
		InsecureSkipVerify: *skipVerifySSL,
	}
	// The certificate/key pair and the CA file are independent options:
	// a CA on its own verifies the broker against a private CA, and a
	// client certificate on its own is enough for mTLS when the broker
	// certificate chains to a public CA. Requiring all three silently
	// ignored whichever subset was configured.
	if (*certFile == "") != (*keyFile == "") {
		log.Fatal("certificate and key must be provided together")
	}
	if *certFile != "" {
		cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
		if err != nil {
			log.Fatal(err)
		}
		t.Certificates = []tls.Certificate{cert}
	}
	if *caFile != "" {
		caCert, err := os.ReadFile(*caFile)
		if err != nil {
			log.Fatal(err)
		}

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCert) {
			log.Fatalf("failed to parse CA certificate file %q", *caFile)
		}
		t.RootCAs = caCertPool
	}
	if *skipVerifySSL && *caFile != "" {
		log.Printf("WARNING: skip-verify is set, so the CA file %q is ignored and the broker certificate is not verified", *caFile)
	}
	return t
}

func main() {
	parseFlags()

	go func() {
		var cycle uint8

		var groupRegexp *regexp.Regexp
		if *groupPattern != "" {
			var err error
			groupRegexp, err = regexp.Compile(*groupPattern)
			if err != nil {
				log.Fatal("Failed to compile regex")
			}
		}

		config := sarama.NewConfig()
		config.ClientID = "kafka-offset-lag-for-prometheus"
		config.Version = sarama.V1_0_0_0
		if *saslUser != "" {
			config.Net.SASL.Enable = true
			config.Net.SASL.User = *saslUser
			config.Net.SASL.Password = *saslPass
		}
		if *algorithm == "sha512" {
			config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient { return &XDGSCRAMClient{HashGeneratorFcn: SHA512} }
			config.Net.SASL.Mechanism = sarama.SASLMechanism(sarama.SASLTypeSCRAMSHA512)
		} else if *algorithm == "sha256" {
			config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient { return &XDGSCRAMClient{HashGeneratorFcn: SHA256} }
			config.Net.SASL.Mechanism = sarama.SASLMechanism(sarama.SASLTypeSCRAMSHA256)
		}
		if *useTLS {
			config.Net.TLS.Enable = true
			config.Net.TLS.Config = createTLSConfiguration()
		}

		client, err := sarama.NewClient(strings.Split(*kafkaBrokers, ","), config)

		if err != nil {
			log.Fatalf("Unable to connect to given brokers: %v", err)
		}

		defer client.Close()

		for {
			time.Sleep(time.Duration(*refreshInt) * time.Second)
			timer := prometheus.NewTimer(LookupHist)
			client.RefreshMetadata()
			// Prometheus SDK never TTLs out data points so tmp consumers last
			// forever. Ugly hack to clean up data points from time to time.
			if cycle >= 99 {
				OffsetLag.Reset()
				CurrentOffset.Reset()
				cycle = 0
			}
			cycle++

			var wg sync.WaitGroup

			// Now lookup our group data using the metadata
			for _, broker := range client.Brokers() {
				// Sarama plays russian roulette with the brokers
				broker.Open(client.Config())
				_, err := broker.Connected()
				if err != nil {
					log.Printf("Could not speak to broker %s. Your advertised.listeners may be incorrect.", broker.Addr())
					continue
				}

				wg.Add(1)

				go func(broker *sarama.Broker) {
					defer wg.Done()
					refreshBroker(broker, client, groupRegexp)
				}(broker)
			}

			wg.Wait()
			timer.ObserveDuration()
		}
	}()

	srv := prometheusListen(*prometheusAddr)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	sig := <-sigCh
	log.Printf("Received signal %s, shutting down.", sig)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("Error during server shutdown: %s", err.Error())
	}
}

func refreshBroker(broker *sarama.Broker, client sarama.Client, groupRegexp *regexp.Regexp) {
	groupsRequest := new(sarama.ListGroupsRequest)
	groupsResponse, err := broker.ListGroups(groupsRequest)

	if err != nil {
		log.Printf("Could not list groups: %s\n", err.Error())
		return
	}

	for group, ptype := range groupsResponse.Groups {
		// do we want to filter by active consumers?
		if *activeOnly && ptype != "consumer" {
			if *debug {
				log.Printf("Skipped group %s because it is not a consumer", group)
			}
			continue
		}
		if groupRegexp != nil && !groupRegexp.MatchString(group) {
			if *debug {
				log.Printf("Skipping group '%s' because it does not match regexp '%s'", group, groupRegexp.String())
			}
			continue
		}
		offsetsRequest := new(sarama.OffsetFetchRequest)
		offsetsRequest.Version = 2
		offsetsRequest.ConsumerGroup = group

		offsetsResponse, err := broker.FetchOffset(offsetsRequest)
		if err != nil {
			log.Printf("Could not get offset: %s\n", err.Error())
			continue
		}

		for topic, partitions := range offsetsResponse.Blocks {

			for partition, block := range partitions {
				if *debug {
					log.Printf("Discovered group: %s, topic: %s, partition: %d, offset: %d\n", group, topic, partition, block.Offset)
				}

				// Offset will be -1 if the group has no committed offset for this partition
				if block.Offset < 0 {
					continue
				}

				partitionLatestOffset, err := client.GetOffset(topic, partition, sarama.OffsetNewest)

				if err != nil {
					log.Printf("Failed to obtain Latest Offset for topic: %s, partition: %d", topic, partition)
					continue
				}

				lag := math.Max(float64(partitionLatestOffset-block.Offset), 0)
				OffsetLag.With(prometheus.Labels{
					"topic": topic, "group": group,
					"partition": strconv.FormatInt(int64(partition), 10),
				}).Set(lag)
				if *enableCurrentOffset {
					CurrentOffset.With(prometheus.Labels{
						"topic": topic, "group": group,
						"partition": strconv.FormatInt(int64(partition), 10),
					}).Set(math.Max(float64(block.Offset), 0))
				}
			}
		}
	}
}
