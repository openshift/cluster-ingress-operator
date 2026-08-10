FROM registry.ci.openshift.org/ocp/builder:rhel-9-golang-1.24-openshift-4.20 AS builder
WORKDIR /ingress-operator
COPY . .
RUN make build

FROM registry.ci.openshift.org/ocp/4.20:base-rhel9
COPY --from=builder /ingress-operator/ingress-operator /usr/bin/
COPY manifests /manifests
# Copy Gateway API manifests used on the current build so users can later rollback
# changes if they want to go back to Gateway API Managed mode and need to fetch
# the right manifests to reapply them on the cluster.
COPY pkg/manifests/assets/gateway-api/gateway.networking.k8s.io_*.yaml /gateway-api-manifests/
ENTRYPOINT ["/usr/bin/ingress-operator"]
LABEL io.openshift.release.operator="true"
LABEL io.k8s.display-name="OpenShift ingress-operator" \
      io.k8s.description="This is a component of OpenShift Container Platform and manages the lifecycle of ingress controller components." \
      maintainer="Miciah Masters <mmasters@redhat.com>"
