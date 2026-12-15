terraform {
  backend "local" {}
}

module "ingress" {
  source = "../../modules/ingress"
}

module "secrets" {
  source = "../../modules/secrets"
}

# An OCI registry works too.
resource "helm_release" "podinfo" {
  name       = "podinfo"
  repository = "oci://ghcr.io/stefanprodan/charts"
  chart      = "podinfo"
  version    = "6.5.4"
}
