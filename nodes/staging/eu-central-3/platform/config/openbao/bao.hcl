# The node id and both addresses come from each machine's environment, which
# compose.yml fills from its machine.env: BAO_RAFT_NODE_ID, BAO_API_ADDR and
# BAO_CLUSTER_ADDR. scripts/host/lib/openbao.sh says how the machines' OpenBao
# instances form one Raft cluster.
storage "raft" {
  path = "/openbao/file"
}

# For the host scripts, through docker exec. Its cluster port is moved off 8201,
# which the TLS listener below takes; without an explicit cluster_address each
# listener claims its own port plus one.
listener "tcp" {
  address         = "127.0.0.1:8200"
  cluster_address = "127.0.0.1:8202"
  tls_disable     = "true"
}

# For the node's other machines, on the machine's own address, behind
# openbao-firewall.sh: the API on 8210, with the certificate the peers pin,
# and Raft on 8201.
listener "tcp" {
  address         = "0.0.0.0:8210"
  cluster_address = "0.0.0.0:8201"
  tls_cert_file   = "/etc/openbao/tls/openbao.crt"
  tls_key_file    = "/etc/openbao/tls/openbao.key"
}

listener "unix" {
  address      = "/openbao/logs/api.sock"
  socket_mode  = "0600"
  socket_user  = "openbao"
  socket_group = "openbao"
}

seal "transit" {
  address    = "https://ssm.staging.fil-forge.com"
  mount_path = "transit"
  key_name   = "appliance-unseal-eu-central-3"
}

ui = false
