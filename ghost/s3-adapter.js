'use strict';

// ghos3, except every upload is stored under a UUID instead of its own name.
const crypto = require('crypto');
const path = require('path');
const GhoS3 = require('../ghos3');

// Patched rather than subclassed: Ghost rejects an adapter whose parent class isn't StorageBase.
GhoS3.prototype.getUniqueFileName = function (file, targetDir) {
    const ext = path.extname(file.name).toLowerCase();
    return this.generateUnique(targetDir, crypto.randomUUID(), ext, 0);
};

module.exports = GhoS3;
