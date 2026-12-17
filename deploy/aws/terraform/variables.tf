variable "region" {
  description = "AWS region. us-east-1 (N. Virginia) is closest to Raleigh; use us-east-2 (Ohio) or a Dallas Local Zone for Starbase, TX shows."
  type        = string
  default     = "us-east-1"
}

variable "name" {
  description = "Name prefix for resources"
  type        = string
  default     = "srt-relay"
}

variable "instance_type" {
  description = "EC2 type. c7i.large (2 vCPU, up to 12.5 Gbps) handles dozens of 10-20 Mbps streams; relaying is I/O bound, not CPU bound."
  type        = string
  default     = "c7i.large"
}

variable "root_volume_gb" {
  type    = number
  default = 20
}

variable "key_name" {
  description = "Existing EC2 key pair for SSH (optional; SSM Session Manager also works)"
  type        = string
  default     = ""
}

variable "ssh_cidrs" {
  description = "CIDRs allowed to SSH. Empty = no SSH ingress."
  type        = list(string)
  default     = []
}

variable "srt_cidrs" {
  description = "CIDRs allowed to reach SRT/SRTLA UDP ports. Starlink/5G public IPs change, so usually 0.0.0.0/0 with passphrases."
  type        = list(string)
  default     = ["0.0.0.0/0"]
}

variable "srt_port" {
  description = "Shared SRT listener (Stream ID routing)"
  type        = number
  default     = 9000
}

variable "srt_fixed_port_range" {
  description = "UDP range for per-stream fixed ports (devices without Stream ID support)"
  type        = object({ from = number, to = number })
  default     = { from = 9001, to = 9100 }
}

variable "srtla_port" {
  description = "SRTLA receiver UDP port (0 = closed)"
  type        = number
  default     = 5000
}

variable "repo_url" {
  description = "Optional git URL cloned to /opt/srt-relay on first boot (private repo: use a read-only deploy key or token URL). Empty = copy the repo yourself."
  type        = string
  default     = ""
  sensitive   = true
}
