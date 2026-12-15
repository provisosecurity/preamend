terraform {
  backend "local" {}
}

module "ingress" {
  source = "../../modules/ingress"
}

module "secrets" {
  source = "../../modules/secrets"
}
