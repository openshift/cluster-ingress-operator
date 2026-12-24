package controller

import (
	"fmt"

	operatorv1 "github.com/openshift/api/operator/v1"

	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	util "github.com/openshift/cluster-ingress-operator/pkg/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// GlobalMachineSpecifiedConfigNamespace is the location for global
	// config.  In particular, the operator will put the configmap with the
	// CA certificate in this namespace.
	GlobalMachineSpecifiedConfigNamespace = "openshift-config-managed"

	// GlobalUserSpecifiedConfigNamespace is the namespace for configuring OpenShift.
	GlobalUserSpecifiedConfigNamespace = "openshift-config"

	// IngressOperatorOwnedAnnotation is the key for the annotation that
	// indicates that the ingress operator owns the annotated resource.
	// Note that this annotation is currently only intended to be added to
	// subscriptions, and only when creating a new subscription.
	IngressOperatorOwnedAnnotation = "ingress.operator.openshift.io/owned"

	// GatewayDNSManagementPolicyAnnotation is the key for an optional
	// annotation on a Gateway API Gateway object that overrides the
	// gateway-service-dns controller's automatic decision of whether to
	// manage DNS for that gateway's listeners.
	//
	// This mirrors IngressController's
	// spec.endpointPublishingStrategy.loadBalancer.dnsManagementPolicy
	// field (operatorv1.LoadBalancerStrategy.DNSManagementPolicy), which
	// takes the same two values, for the same purpose: an IngressController
	// whose scope is Internal typically sets dnsManagementPolicy to
	// "Unmanaged" so that the operator does not publish a DNSRecord at all,
	// leaving DNS entirely to a separately-configured ExternalDNS CR that
	// targets only the private zone. Gateway API cannot gain a new typed
	// spec field of its own -- Gateway/GatewayClass are upstream Gateway
	// API types that this operator does not own -- so the same override is
	// expressed here as an annotation instead.
	//
	// Recognized values are "Managed" and "Unmanaged"
	// (operatorv1.ManagedLoadBalancerDNS / operatorv1.UnmanagedLoadBalancerDNS).
	// If the annotation is absent or set to any other value, the gateway
	// keeps the default, pre-existing behavior: DNS management is decided
	// solely by dnsrecord.ManageDNSForDomain (i.e. Managed whenever the
	// listener's hostname is a subdomain of the cluster's base domain).
	//
	// When this annotation is set to "Unmanaged", the gateway-service-dns
	// controller does not create (or continues to skip creating) a
	// DNSRecord for the affected listener hostnames at all, exactly as
	// IngressController does. As with router-internal, cluster admins are
	// then responsible for publishing the hostname into whichever zone(s)
	// they choose -- for example, via a dedicated ExternalDNS CR scoped to
	// the private zone.
	GatewayDNSManagementPolicyAnnotation = "ingress.operator.openshift.io/gateway-dns-management-policy"

	// ControllerDeploymentLabel identifies a deployment as an ingress controller
	// deployment, and the value is the name of the owning ingress controller.
	ControllerDeploymentLabel = "ingresscontroller.operator.openshift.io/deployment-ingresscontroller"

	// ControllerDeploymentHashLabel identifies an ingress controller
	// deployment's generation.  This label is used for affinity, to
	// colocate replicas of different generations of the same ingress
	// controller, and for anti-affinity, to prevent colocation of replicas
	// of the same generation of the same ingress controller.
	ControllerDeploymentHashLabel = "ingresscontroller.operator.openshift.io/hash"

	// CanaryDaemonsetLabel identifies a daemonset as an ingress canary daemonset, and
	// the value is the name of the owning canary controller.
	CanaryDaemonSetLabel = "ingresscanary.operator.openshift.io/daemonset-ingresscanary"

	DefaultOperatorNamespace = "openshift-ingress-operator"
	DefaultOperandNamespace  = "openshift-ingress"

	// DefaultCanaryNamespace is the default namespace for
	// the ingress canary check resources.
	DefaultCanaryNamespace = "openshift-ingress-canary"

	// Remote worker label, used for node affinity of router deployment.
	// Router should not run on remote worker nodes
	RemoteWorkerLabel = "node.openshift.io/remote-worker"

	// OpenshiftOperatorNamespace is the default namespace for
	// the openshift operator resources.
	OpenshiftOperatorNamespace = "openshift-operators"

	// OpenShiftGatewayClassControllerName is the string by which a
	// gatewayclass identifies itself as belonging to OpenShift Istio.  If a
	// gatewayclass's spec.controllerName field is set to this value, then
	// the gatewayclass is ours.
	OpenShiftGatewayClassControllerName = "openshift.io/gateway-controller/v1"

	// OpenShiftDefaultGatewayClassName is the name of the default
	// gatewayclass that Istio creates when it is installed.
	OpenShiftDefaultGatewayClassName = "openshift-default"

	// OpenShiftClusterIPGatewayClassName names the GatewayClass for the managed ClusterIP profile.
	OpenShiftClusterIPGatewayClassName = "openshift-clusterip"

	// ManagedGatewayClassProfileLabel marks operator-managed GatewayClass profiles as an output label.
	ManagedGatewayClassProfileLabel = "ingress.operator.openshift.io/managed-gatewayclass-profile"

	// GatewayClassDefaultsLabel associates a defaults ConfigMap with its GatewayClass.
	GatewayClassDefaultsLabel = "gateway.istio.io/defaults-for-class"

	// OpenShiftGatewayCARootCertName is the name of the configmap with the
	// CA bundle that Istio creates for the Istio CR that this operator
	// creates.
	OpenShiftGatewayCARootCertName = "openshift-gw-ca-root-cert"

	// IstioRevLabelKey is the key for the gateway label that Istio checks
	// for to determine whether it should reconcile that gateway.
	IstioRevLabelKey = "istio.io/rev"

	GatewayClassIndexFieldName = "gatewayclassController"

	// GatewayNameLabelKey is the key of a label that Istio adds to
	// deployments that it creates for gateways that it manages.  Istio uses
	// this label in the selector of any service that it creates for a
	// gateway.
	GatewayNameLabelKey = "gateway.networking.k8s.io/gateway-name"

	// ManagedByIstioLabelKey is the key of a label that Istio adds to
	// resources that it manages.
	ManagedByIstioLabelKey = "gateway.istio.io/managed"

	// ServiceMeshOperatorSubscriptionPackage represents the name of the package
	// on a OLM subscription that installs OSSM
	ServiceMeshOperatorSubscriptionPackage = "servicemeshoperator3"
)

// IngressClusterOperatorName returns the namespaced name of the ClusterOperator
// resource for the operator.
func IngressClusterOperatorName() types.NamespacedName {
	return types.NamespacedName{
		Name: "ingress",
	}
}

// IngressClusterConfigName returns the namespaced name of the ingress.config.openshift.io
// resource for the operator.
func IngressClusterConfigName() types.NamespacedName {
	return types.NamespacedName{
		Name: "cluster",
	}
}

// InfrastructureClusterConfigName returns the namespaced name of the infrastructure.config.openshift.io
// resource of the cluster.
func InfrastructureClusterConfigName() types.NamespacedName {
	return types.NamespacedName{
		Name: "cluster",
	}
}

// FeatureGateClusterConfigName returns the namespaced name of the
// featuregates.config.openshift.io resource of the cluster.
func FeatureGateClusterConfigName() types.NamespacedName {
	return types.NamespacedName{
		Name: "cluster",
	}
}

// RouterDeploymentName returns the namespaced name for the router deployment.
func RouterDeploymentName(ci *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultOperandNamespace,
		Name:      "router-" + ci.Name,
	}
}

// RouterNetworkPolicyName returns the namespaced name for the router network policy.
func RouterNetworkPolicyName(ci *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultOperandNamespace,
		Name:      "router-" + ci.Name,
	}
}

// RouterCASecretName returns the namespaced name for the router CA secret.
// This secret holds the CA certificate that the operator will use to create
// default certificates for ingresscontrollers.
func RouterCASecretName(operatorNamespace string) types.NamespacedName {
	return types.NamespacedName{
		Namespace: operatorNamespace,
		Name:      "router-ca",
	}
}

// DefaultIngressCertConfigMapName returns the namespaced name for the default ingress cert configmap.
// The operator uses this configmap to publish the public key that golang clients can use to trust
// the default ingress wildcard serving cert.
func DefaultIngressCertConfigMapName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: GlobalMachineSpecifiedConfigNamespace,
		Name:      "default-ingress-cert",
	}
}

// RouterCertsGlobalSecretName returns the namespaced name for the router certs
// secret.  The operator uses this secret to publish the default certificates and
// their keys, so that the authentication operator can configure the OAuth server
// to use the same certificates.
func RouterCertsGlobalSecretName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: GlobalMachineSpecifiedConfigNamespace,
		Name:      "router-certs",
	}
}

// RouterOperatorGeneratedDefaultCertificateSecretName returns the namespaced name for
// the operator-generated router default certificate secret.
func RouterOperatorGeneratedDefaultCertificateSecretName(ci *operatorv1.IngressController, namespace string) types.NamespacedName {
	return types.NamespacedName{
		Namespace: namespace,
		Name:      fmt.Sprintf("router-certs-%s", ci.Name),
	}
}

// ClientCAConfigMapName returns the namespaced name for the operator-managed
// client CA configmap, which is a copy of the user-managed configmap from the
// openshift-config namespace.
func ClientCAConfigMapName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: "openshift-ingress",
		Name:      "router-client-ca-" + ic.Name,
	}
}

// RsyslogConfigMapName returns the namespaced name for the rsyslog configmap.
func RsyslogConfigMapName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultOperandNamespace,
		Name:      "rsyslog-conf-" + ic.Name,
	}
}

// HttpErrorCodePageConfigMapName returns the namespaced name for the errorpage configmap.
func HttpErrorCodePageConfigMapName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultOperandNamespace,
		Name:      ic.Name + "-errorpages",
	}
}

// RouterPodDisruptionBudgetName returns the namespaced name for the router
// deployment's pod disruption budget.
func RouterPodDisruptionBudgetName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultOperandNamespace,
		Name:      "router-" + ic.Name,
	}
}

// RouterEffectiveDefaultCertificateSecretName returns the namespaced name for
// the in-use router default certificate secret.
func RouterEffectiveDefaultCertificateSecretName(ci *operatorv1.IngressController, namespace string) types.NamespacedName {
	if cert := ci.Spec.DefaultCertificate; cert != nil {
		return types.NamespacedName{Namespace: namespace, Name: cert.Name}
	}
	return RouterOperatorGeneratedDefaultCertificateSecretName(ci, namespace)
}

// ServiceCAConfigMapName returns the namespaced name for the
// configmap with the service CA bundle.
func ServiceCAConfigMapName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultOperandNamespace,
		Name:      "service-ca-bundle",
	}
}

func IngressControllerDeploymentLabel(ic *operatorv1.IngressController) string {
	return ic.Name
}

func IngressControllerDeploymentPodSelector(ic *operatorv1.IngressController) *metav1.LabelSelector {
	return &metav1.LabelSelector{
		MatchLabels: map[string]string{
			ControllerDeploymentLabel: IngressControllerDeploymentLabel(ic),
		},
	}
}

func InternalIngressControllerServiceName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{Namespace: DefaultOperandNamespace, Name: "router-internal-" + ic.Name}
}

func IngressControllerServiceMonitorName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultOperandNamespace,
		Name:      "router-" + ic.Name,
	}
}

func LoadBalancerServiceName(ic *operatorv1.IngressController) types.NamespacedName {
	return LoadBalancerServiceNameFromICName(ic.Name)
}

func LoadBalancerServiceNameFromICName(icName string) types.NamespacedName {
	return types.NamespacedName{Namespace: DefaultOperandNamespace, Name: "router-" + icName}
}

func LoadBalancerServiceNameFromGatewayName(gatewayName string) types.NamespacedName {
	return types.NamespacedName{Namespace: DefaultOperandNamespace, Name: gatewayName + "-" + OpenShiftDefaultGatewayClassName}
}

func NodePortServiceName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{Namespace: DefaultOperandNamespace, Name: "router-nodeport-" + ic.Name}
}

func WildcardDNSRecordName(ic *operatorv1.IngressController) types.NamespacedName {
	return types.NamespacedName{
		Namespace: ic.Namespace,
		Name:      fmt.Sprintf("%s-wildcard", ic.Name),
	}
}

func CanaryDaemonSetName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultCanaryNamespace,
		Name:      "ingress-canary",
	}
}

func CanaryDaemonSetPodSelector(canaryControllerName string) *metav1.LabelSelector {
	return &metav1.LabelSelector{
		MatchLabels: map[string]string{
			CanaryDaemonSetLabel: canaryControllerName,
		},
	}
}

func CanaryServiceName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultCanaryNamespace,
		Name:      "ingress-canary",
	}
}

func CanaryRouteName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultCanaryNamespace,
		Name:      "canary",
	}
}

func CanaryCertificateName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultCanaryNamespace,
		Name:      "canary-serving-cert",
	}
}

func CanaryServiceAccountName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultCanaryNamespace,
		Name:      "ingress-canary",
	}
}

func CanaryNetworkPolicyName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: DefaultCanaryNamespace,
		Name:      "ingress-canary",
	}
}

func IngressClassName(ingressControllerName string) types.NamespacedName {
	return types.NamespacedName{Name: "openshift-" + ingressControllerName}
}

// IstioName returns the namespaced name for the Istio CR that the ingress
// operator creates when Gateway API is enabled.
func IstioName(operandNamespace string) types.NamespacedName {
	return types.NamespacedName{
		Namespace: "", // The Istio CR is cluster-scoped.
		Name:      "openshift-gateway",
	}
}

// ServiceMeshOperatorSubscriptionName returns the namespaced name for a
// Subscription CR to install the OpenShift Service Mesh Operator.
func ServiceMeshOperatorSubscriptionName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: OpenshiftOperatorNamespace,
		Name:      "servicemeshoperator3",
	}
}

// GatewayDNSRecordName returns the namespaced name for a DNSRecord CR
// associated with a Gateway.  This CR is created in the Gateway's namespace and
// is named using the Gateway's name, listener's hashed host name, and the
// suffix "-wildcard".
func GatewayDNSRecordName(gateway *gatewayapiv1.Gateway, host string) types.NamespacedName {
	return types.NamespacedName{
		Namespace: gateway.Namespace,
		Name:      fmt.Sprintf("%s-%s-wildcard", gateway.Name, util.Hash(host)),
	}
}

func GatewayNetworkPolicyName(gateway *gatewayapiv1.Gateway) types.NamespacedName {
	return types.NamespacedName{
		Namespace: gateway.Namespace,
		Name:      fmt.Sprintf("%s-allow", gateway.Name),
	}
}

func IstiodNetworkPolicyName() types.NamespacedName {
	return types.NamespacedName{
		Name:      "istiod-allow",
		Namespace: "openshift-ingress",
	}
}

// ManagedProfileConfigMapDefaultsName returns the namespaced name for the
// gatewayclass defaults ConfigMap that Sail renders for a managed GatewayClass
// profile.
func ManagedProfileConfigMapDefaultsName(operandNamespace, profileName string) types.NamespacedName {
	return types.NamespacedName{
		Namespace: operandNamespace,
		Name:      "istio-" + IstioName("").Name + "-gatewayclass-" + profileName,
	}
}
