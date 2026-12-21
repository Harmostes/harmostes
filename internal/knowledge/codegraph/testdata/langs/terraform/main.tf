provider "aws" {
  region = var.region
}

resource "aws_s3_bucket" "orders" {
  bucket = "orders-${var.region}"
}
