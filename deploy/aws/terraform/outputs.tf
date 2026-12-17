output "public_ip" {
  description = "Elastic IP: point your DNS A record here, and use it in Kiloview E3/D300 if you have no DNS name"
  value       = aws_eip.relay.public_ip
}

output "dashboard_url" {
  value = "https://<your RELAY_DOMAIN> (or http://${aws_eip.relay.public_ip} before DNS/TLS)"
}

output "srt_listener" {
  value = "srt://${aws_eip.relay.public_ip}:${var.srt_port}"
}

output "ssh" {
  value = var.key_name != "" ? "ssh ubuntu@${aws_eip.relay.public_ip}" : "use AWS SSM Session Manager (no key pair set)"
}
