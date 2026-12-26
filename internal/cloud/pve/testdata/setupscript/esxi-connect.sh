# ProxCloud: connect a trusted ESXi source. Paste into a root shell on one node.
perl - 'vm-source' 'host.example.test' 'reader@vsphere.local' 'proxcloud@pve!platform' <<'ESXI'
use strict;
use warnings;
use JSON::PP;
sub rows {
  open my $fh, '-|', @_, '--output-format', 'json' or die "Cannot run @_\n";
  my $rows = decode_json(join '', <$fh>);
  close $fh or die "@_ failed\n";
  die "Cannot read @_\n" unless ref $rows eq 'ARRAY';
  return @$rows;
}
sub run { system(@_) == 0 or die "@_ failed\n" }
my ($id, $host, $user, $token, @tls) = @ARGV;
my $path = "/storage/$id";
sub source {
  my ($store) = grep { $_->{storage} eq $id } rows(qw(pvesh get /storage));
  die "Storage $id does not match this ESXi source.\n" if $store and
    not ($store->{type} eq 'esxi' and $store->{server} eq $host and $store->{username} eq $user);
  return $store;
}
my $store = source();
die "Check the port and certificate settings of $id.\n" if $store and
  not (($store->{port} // 443) == 443 and ($store->{'skip-cert-verification'} // 0) == (@tls ? 1 : 0));
my %tokens = map { $_->{userid} => $_->{tokens} // [] } rows(qw(pvesh get /access/users --full 1));
my ($portal, $name) = split '!', $token;
die "Set up the portal token first.\n" unless grep { $_->{tokenid} eq $name } @{$tokens{$portal} // []};
my @acl = grep { $_->{path} eq $path } rows(qw(pveum acl list));
sub grant {
  my ($kind, $who, $role) = @_;
  return if grep { $_->{type} eq $kind and $_->{ugid} eq $who and $_->{roleid} eq $role and ($_->{propagate} // 1) == 0 } @acl;
  run('pveum', 'acl', 'modify', $path, "--${kind}s", $who, '--roles', $role, '--propagate', 0);
}
unless ($store) {
  die "Check the existing permissions or password file for $id.\n" if @acl or -e "/etc/pve/priv/storage/$id.pw";
  # Only pvesm prompts for the password. Keep the new store disabled until all grants succeed.
  warn "WARNING: Skipping certificate verification; only enable on fully trusted networks.\n" if @tls;
  open STDIN, '<', '/dev/tty' or die "Run in a terminal.\n";
  run('pvesm', 'add', 'esxi', $id, '--server', $host, '--username', $user,
      '--content', 'import', '--disable', 1, @tls, '--password');
}
for my $service (qw(capmox@pve csi@pve images@pve)) {
  next unless exists $tokens{$service};
  grant('user', $service, 'NoAccess');
  grant('token', $service . '!' . $_->{tokenid}, 'NoAccess') for @{$tokens{$service}};
}
grant('user', $portal, 'PVEDatastoreAdmin');
grant('token', $token, 'PVEDatastoreAdmin');
run('pvesm', 'set', $id, '--disable', 0) unless $store;
ESXI
