"""The only bytes the portal may replace in the prepared ISO."""
import hashlib
import mmap
import secrets


MARKER = b"# proxcloud-answer-v1 "


def placeholder(_):
    answer = f'''# proxcloud-answer-v1 {secrets.token_hex(16)}
[global]
keyboard = "en-us"
country = "us"
fqdn = "placeholder.example.org"
mailto = "root@example.org"
timezone = "UTC"
root-password-hashed = "!"
reboot-on-error = false
reboot-mode = "power-off"
[network]
source = "from-dhcp"
[disk-setup]
filesystem = "ext4"
filter.ID_SERIAL_SHORT = "proxcloud-placeholder"
'''
    return answer.ljust(16383, '#') + '\n'


def media_sha(path, answer):
    with open(path, 'rb') as f, mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_READ) as image:
        start = image.find(MARKER)
        if (start < 0 or image.find(MARKER, start + 1) >= 0 or
                image[start:start + 16384] != answer.encode('ascii')):
            raise ValueError('This Proxmox release did not preserve exactly one unchanged 16384-byte answer in the ISO')
        return hashlib.sha256(image).hexdigest()


def common_image(copies):
    return max(set.intersection(*(set(paths) for paths in copies)), default='')


class FilterModule:
    def filters(self):
        return {'pc_server_answer': placeholder, 'pc_server_sha': media_sha, 'pc_common_image': common_image}
