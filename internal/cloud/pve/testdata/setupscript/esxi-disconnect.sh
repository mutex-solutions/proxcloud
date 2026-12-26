# ProxCloud: disconnect a trusted ESXi source. Paste into a root shell on one node.
perl - 'vm-source' 'host.example.test' 'reader@vsphere.local' <<'ESXI'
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
use IO::Handle;
print STDERR "Type $id to remove this ESXi source and all permissions on $path: ";
open my $tty, '<', '/dev/tty' or die "Run in a terminal.\n";
chomp(my $answer = <$tty> // '');
die "Cancelled.\n" unless $answer eq $id;
die "Storage $id does not exist.\n" unless source();
my $dir = '/etc/pve/local/qemu-server';
opendir my $vms, $dir or die "Cannot read $dir\n";
for my $file (readdir $vms) {
  next unless $file =~ /^\d+\.conf$/;
  open my $vm, '<', "$dir/$file" or die "Cannot read $file\n";
  while (<$vm>) {
    next unless s/^(?:(?:ide|sata|scsi|virtio|efidisk|tpmstate|unused)\d+|vmstate)://;
    die "$file still uses $id.\n" if /(?:^|[\s=,])\Q$id\E:/;
  }
  die "Cannot read $file\n" if $vm->error;
}
run('pvesm', 'remove', $id);
for my $row (rows(qw(pveum acl list))) {
  next unless $row->{path} eq $path;
  run('pveum', 'acl', 'delete', $path, "--$row->{type}s", $row->{ugid}, '--roles', $row->{roleid});
}
ESXI
