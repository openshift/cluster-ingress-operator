# Istio Version Override

Ingress Operator implements Gateway API through OpenShift Service Mesh, which is
based on Istio and Envoy (see the [gateway-api-with-cluster-ingress-operator](https://github.com/openshift/enhancements/blob/master/enhancements/ingress/gateway-api-with-cluster-ingress-operator.md)
enhancement proposal).  When Gateway API is enabled on a cluster, Ingress
Operator installs Istio directly using the Sail Library.  In usual operation,
the version of Istio comes from [the Ingress Operator deployment manifest](../manifests/02-deployment.yaml).
However, Ingress Operator provides an **unsupported** annotation by which the
version of Istio can be overridden.

**Note: This annotation is only intended for use by OpenShift developers.
Use of this annotation is unsupported**

To use the annotation, specify it when creating the GatewayClass:

``` shell
oc create -f -<<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: openshift-default
  annotations:
    unsupported.do-not-use.openshift.io/istio-version: v1.26-latest
spec:
  controllerName: openshift.io/gateway-controller/v1
EOF
```

The requested version must be one that the Sail Library vendored by Ingress
Operator supports.  When running the end-to-end tests, setting the
`CUSTOM_ISTIO_VERSION` environment variable makes the tests create the
GatewayClass with this annotation.
