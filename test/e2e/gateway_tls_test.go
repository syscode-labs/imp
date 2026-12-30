//go:build e2e
// +build e2e

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

// checkInstalledGateway uses the one-node, guestless Kind fixture. Read the
// public CA from its CertificateRequest, without fetching either TLS key.
func checkInstalledGateway(name string) {
	By("verifying the installed gateway certificate and sandbox identity")
	const authority = "imp-sandbox-gateway." + namespace + ".svc"
	var sb sandbox.ImpSandbox
	Eventually(func(g Gomega) {
		raw, err := exec.Command("kubectl", "get", "impsandbox", name, "-n", namespace, "-o", "json").Output()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(json.Unmarshal(raw, &sb)).To(Succeed())
		g.Expect(sb.Status.VMName).To(Equal(name))
		g.Expect(sb.Status.SessionSecretRef).NotTo(BeNil())
		g.Expect(sb.Status.SessionSecretRef.Name).To(Equal(name + "-session"))
	}, time.Minute, time.Second).Should(Succeed())
	get := func(resource, object, path string) string {
		// Never send fixture credentials through the command logger.
		args := []string{"get", resource, "-n", namespace, "-o", "jsonpath=" + path}
		if object != "" {
			args = append(args, object)
		}
		out, err := exec.Command("kubectl", args...).Output()
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(string(out))
	}
	ca, err := base64.StdEncoding.DecodeString(get("certificaterequests.cert-manager.io", "", `{.items[?(@.metadata.ownerReferences[0].name=="imp-sandbox-gateway-ca")].status.certificate}`))
	Expect(err).NotTo(HaveOccurred())
	roots := x509.NewCertPool()
	Expect(roots.AppendCertsFromPEM(ca)).To(BeTrue())
	ip := get("nodes", "", "{.items[0].status.addresses[?(@.type==\"InternalIP\")].address}")
	Expect(net.ParseIP(ip)).NotTo(BeNil())
	conn, err := grpc.NewClient("passthrough:///"+net.JoinHostPort(ip, "9443"),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: roots, ServerName: authority, MinVersion: tls.VersionTLS13,
		})), grpc.WithAuthority(authority))
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = conn.Close() }()
	readBearer := func() string {
		token, err := base64.StdEncoding.DecodeString(get("secret", sb.Status.SessionSecretRef.Name, "{.data.token}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(len(token)).To(BeNumerically(">", 0))

		return string(token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	auth := func(uid, bearer string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+bearer,
			"imp-sandbox-uid", uid, "imp-sandbox-namespace", namespace, "imp-sandbox-vm-name", sb.Status.VMName)
	}
	health := healthpb.NewHealthClient(conn)
	first := readBearer()
	_, err = health.Check(auth("other", first), &healthpb.HealthCheckRequest{}, grpc.WaitForReady(true))
	Expect(status.Code(err)).To(Equal(codes.Unauthenticated))
	valid := auth(string(sb.UID), first)
	resp, err := health.Check(valid, &healthpb.HealthCheckRequest{})
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.Status).To(Equal(healthpb.HealthCheckResponse_SERVING))
	gateway := gwpb.NewSandboxGatewayClient(conn)
	stat := func(vm string) codes.Code {
		_, err := gateway.Stat(valid, &gwpb.StatRequest{Vm: &gwpb.VMRef{Namespace: namespace, VmName: vm}, Path: "/"})
		return status.Code(err)
	}
	Expect(stat("other")).To(Equal(codes.PermissionDenied))
	Expect(stat(sb.Status.VMName)).To(Equal(codes.Unavailable))

	By("rejecting the expired session and accepting its controller-issued replacement")
	Eventually(func() codes.Code {
		_, err := health.Check(valid, &healthpb.HealthCheckRequest{})
		return status.Code(err)
	}, 45*time.Second, time.Second).Should(Equal(codes.Unauthenticated))
	renewed := readBearer()
	Expect(renewed != first).To(BeTrue(), "expected the session Secret to have been renewed")
	resp, err = health.Check(auth(string(sb.UID), renewed), &healthpb.HealthCheckRequest{})
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.Status).To(Equal(healthpb.HealthCheckResponse_SERVING))
}
