variable "testbox_bucket_name" {
  description = "Dedicated, existing private bucket for TestBox payloads. Empty disables the example resources."
  type        = string
  default     = ""
}

resource "aws_dynamodb_table" "testboxes" {
  count        = var.testbox_bucket_name == "" ? 0 : 1
  name         = "runs-fleet-testboxes"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }

  attribute {
    name = "active"
    type = "S"
  }

  global_secondary_index {
    name            = "active-boxes"
    hash_key        = "active"
    projection_type = "ALL"
  }
}

resource "aws_ssm_document" "testbox" {
  count           = var.testbox_bucket_name == "" ? 0 : 1
  name            = "runs-fleet-testbox"
  document_type   = "Command"
  document_format = "JSON"
  content = jsonencode({
    schemaVersion = "2.2"
    parameters    = { ticket = { type = "String", interpolationType = "ENV_VAR", allowedPattern = "^[A-Za-z0-9_-]+$" } }
    mainSteps = [{
      action = "aws:runShellScript"
      name   = "relay"
      inputs = { timeoutSeconds = "3660", runCommand = ["exec /usr/sbin/runuser -u ec2-user -- /usr/local/bin/runs-fleet-testbox relay \"$SSM_ticket\""] }
    }]
  })
}

resource "aws_iam_role_policy" "testbox" {
  count = var.testbox_bucket_name == "" ? 0 : 1
  name  = "testbox"
  role  = aws_iam_role.orchestrator.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = ["dynamodb:GetItem", "dynamodb:PutItem"], Resource = aws_dynamodb_table.testboxes[0].arn },
      { Effect = "Allow", Action = "dynamodb:Query", Resource = "${aws_dynamodb_table.testboxes[0].arn}/index/active-boxes" },
      { Effect = "Allow", Action = "ssm:SendCommand", Resource = aws_ssm_document.testbox[0].arn },
      { Effect = "Allow", Action = "ssm:SendCommand", Resource = local.instance_arn, Condition = { StringEquals = { "ssm:resourceTag/runs-fleet:testbox-table" = aws_dynamodb_table.testboxes[0].name } } },
      { Effect = "Allow", Action = "ssm:GetCommandInvocation", Resource = "*" },
      { Effect = "Allow", Action = "s3:ListBucket", Resource = "arn:aws:s3:::${var.testbox_bucket_name}" },
      { Effect = "Allow", Action = ["s3:PutObject", "s3:GetObject"], Resource = "arn:aws:s3:::${var.testbox_bucket_name}/testboxes/*" }
    ]
  })
}

resource "aws_s3_bucket_lifecycle_configuration" "testbox" {
  count  = var.testbox_bucket_name == "" ? 0 : 1
  bucket = var.testbox_bucket_name

  rule {
    id     = "expire-testbox-operations"
    status = "Enabled"
    filter { prefix = "testboxes/" }
    expiration { days = 1 }
  }
}
