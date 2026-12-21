# DNS for the staging/eu-south-9 drill node in Madrid. This root creates no
# host resources.
provider "aws" {
  region              = "us-east-2"
  allowed_account_ids = [module.constants.nonprod_account_id]

  default_tags {
    tags = {
      Project = "forge-nodes"
      Node    = "staging-eu-south-9"
    }
  }
}

module "constants" {
  source = "../../../modules/shared/constants"
}

data "aws_route53_zone" "forge" {
  name         = "staging.fil-forge.com."
  private_zone = false
}

data "aws_route53_zone" "content" {
  name         = "staging.filonecontent.com."
  private_zone = false
}

locals {
  # The machine that runs Caddy and the apps: machine a, filorg-2, which
  # starts as the active machine. A failover to machine b changes this to
  # 89.222.104.193 and applies it. A short TTL so the change reaches clients
  # within a drill.
  active_machine_ip = "89.222.104.194"
}

# piri-0, the one Piri in nodes/staging/eu-south-9/apps/compose.yml.
resource "aws_route53_record" "piri" {
  for_each = toset(["piri-0"])

  zone_id = data.aws_route53_zone.forge.zone_id
  name    = "${each.key}.eu-south-9.staging.fil-forge.com"
  type    = "A"
  ttl     = 60
  records = [local.active_machine_ip]
}

resource "aws_route53_record" "ingot" {
  zone_id = data.aws_route53_zone.content.zone_id
  name    = "s3.eu-south-9.staging.filonecontent.com"
  type    = "A"
  ttl     = 60
  records = [local.active_machine_ip]
}
