data "aws_ami" "ubuntu" {
  most_recent = true
  owners      = ["099720109477"] # Canonical
  filter {
    name   = "name"
    values = ["ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*"]
  }
  filter {
    name   = "architecture"
    values = ["x86_64"]
  }
}

data "aws_vpc" "default" {
  default = true
}

resource "aws_security_group" "relay" {
  name        = "${var.name}-sg"
  description = "SRT relay: SRT/SRTLA UDP, HTTPS dashboard"
  vpc_id      = data.aws_vpc.default.id

  ingress {
    description = "SRT shared listener"
    protocol    = "udp"
    from_port   = var.srt_port
    to_port     = var.srt_port
    cidr_blocks = var.srt_cidrs
  }

  ingress {
    description = "SRT fixed per-stream ports"
    protocol    = "udp"
    from_port   = var.srt_fixed_port_range.from
    to_port     = var.srt_fixed_port_range.to
    cidr_blocks = var.srt_cidrs
  }

  dynamic "ingress" {
    for_each = var.srtla_port > 0 ? [var.srtla_port] : []
    content {
      description = "SRTLA receiver"
      protocol    = "udp"
      from_port   = ingress.value
      to_port     = ingress.value
      cidr_blocks = var.srt_cidrs
    }
  }

  ingress {
    description = "HTTP (ACME + redirect)"
    protocol    = "tcp"
    from_port   = 80
    to_port     = 80
    cidr_blocks = ["0.0.0.0/0"]
  }

  ingress {
    description = "HTTPS dashboard + WebSocket"
    protocol    = "tcp"
    from_port   = 443
    to_port     = 443
    cidr_blocks = ["0.0.0.0/0"]
  }

  dynamic "ingress" {
    for_each = length(var.ssh_cidrs) > 0 ? [1] : []
    content {
      description = "SSH"
      protocol    = "tcp"
      from_port   = 22
      to_port     = 22
      cidr_blocks = var.ssh_cidrs
    }
  }

  egress {
    protocol    = "-1"
    from_port   = 0
    to_port     = 0
    cidr_blocks = ["0.0.0.0/0"]
  }

  tags = { Name = "${var.name}-sg" }
}

resource "aws_instance" "relay" {
  ami                    = data.aws_ami.ubuntu.id
  instance_type          = var.instance_type
  key_name               = var.key_name != "" ? var.key_name : null
  vpc_security_group_ids = [aws_security_group.relay.id]
  user_data = templatefile("${path.module}/cloud-init.yaml", {
    repo_url = var.repo_url
  })
  user_data_replace_on_change = false

  root_block_device {
    volume_size = var.root_volume_gb
    volume_type = "gp3"
    encrypted   = true
  }

  metadata_options {
    http_tokens = "required"
  }

  tags = { Name = var.name }
}

resource "aws_eip" "relay" {
  domain   = "vpc"
  instance = aws_instance.relay.id
  tags     = { Name = "${var.name}-eip" }
}
