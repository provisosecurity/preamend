variable "chart_version" {
  type    = string
  default = "4.9.1"
}

resource "helm_release" "ingress_nginx" {
  name       = "ingress-nginx"
  namespace  = "ingress"
  repository = "https://kubernetes.github.io/ingress-nginx"
  chart      = "ingress-nginx"
  version    = var.chart_version

  # Gone from the chart by 4.15. Helm ignores it without a word.
  set {
    name  = "controller.opentelemetry.enabled"
    value = "true"
  }
}
